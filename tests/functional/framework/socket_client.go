package framework

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"go.uber.org/zap"
)

// ReadTimeout is the per-read timeout SendAndReceivePacket waits for a
// single reply.
//
// Measured against a CPU-starved CI runner across roughly 38000 sends,
// reply latency was p50 10ms and p99 53ms, and the single miss observed
// still arrived at 114ms rather than being lost. The timeout gives roughly
// 18x headroom over that observed maximum.
const ReadTimeout = 2 * time.Second

// replyBudgetPool bounds how many timed-out reads a ReplyBudget absorbs
// before it stops waiting the full ReadTimeout on that subtest.
const replyBudgetPool = 6 * time.Second

// exhaustedReadTimeout is the per-read timeout SendAndReceivePacket falls
// back to once its ReplyBudget is drained, the same timeout the socket
// protocol used before ReplyBudget existed.
const exhaustedReadTimeout = 100 * time.Millisecond

// ReplyBudget bounds how many reads one subtest will wait out for replies
// that never arrive.
//
// A caller creates one ReplyBudget per subtest and passes it to every
// SendAndReceivePacket call in that subtest. A reply that arrives costs the
// pool nothing, because only a timed-out read debits it. Once drained, later
// reads still wait at exhaustedReadTimeout rather than skipping outright, so
// a reply that arrives promptly is still collected. The debit is a flat
// per-read cap, not an elapsed-time one, so a single read can still exceed it.
type ReplyBudget struct {
	mu        sync.Mutex
	remaining time.Duration
}

// NewReplyBudget returns a ReplyBudget with a fresh pool for one subtest.
func NewReplyBudget() *ReplyBudget {
	return &ReplyBudget{remaining: replyBudgetPool}
}

// exhausted reports whether prior timeouts have drained the pool.
func (b *ReplyBudget) exhausted() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.remaining <= 0
}

// debit charges d against the pool after a timed-out read.
func (b *ReplyBudget) debit(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.remaining -= d
}

// socketClientInner holds the shared connection state that should not be copied
// between SocketClient instances. This allows multiple SocketClient wrappers
// with different loggers to share the same underlying connection.
type socketClientInner struct {
	conn       net.Conn      // Active network connection to QEMU socket
	connMutex  sync.Mutex    // Protects conn field during Connect/Close operations
	port       int           // TCP port number for TCP socket connections
	socketPath string        // Unix socket path for Unix socket connections
	timeout    time.Duration // Default timeout for read/write operations
}

// SocketClient handles bidirectional communication with QEMU virtual machine
// network interfaces through socket connections. It supports both TCP and Unix
// socket connections for packet injection and capture in testing scenarios.
//
// The client provides:
//   - Reliable packet transmission with length prefixing
//   - Packet reception with filtering and timeout handling
//   - Connection management with automatic retry logic
//   - MAC address-based packet filtering for test isolation
//   - Configurable timeouts and logging for debugging
//
// All network operations include proper error handling and timeout management
// to ensure robust testing in various network conditions.
type SocketClient struct {
	inner *socketClientInner // Shared connection state (not copied)
	log   *zap.SugaredLogger // Logger for debugging and monitoring (can be different per instance)
}

// SocketClientOption defines functional options for configuring SocketClient
// instances. This pattern allows flexible initialization with optional parameters
// while maintaining clean API design and backward compatibility.
type SocketClientOption func(*SocketClient) error

// WithTimeout configures the default timeout for socket read and write operations.
// This timeout applies to both packet transmission and reception operations,
// providing consistent behavior across all network interactions.
//
// Parameters:
//   - timeout: Duration for socket operation timeouts (must be positive)
//
// Returns:
//   - SocketClientOption: Functional option that sets the timeout
//   - error: An error if the timeout value is invalid (zero or negative)
//
// Example:
//
//	client, err := NewSocketClient(path, WithTimeout(5*time.Second))
func WithTimeout(timeout time.Duration) SocketClientOption {
	return func(sc *SocketClient) error {
		if timeout <= 0 {
			return fmt.Errorf("timeout must be positive, got: %v", timeout)
		}
		sc.inner.timeout = timeout
		return nil
	}
}

// NewSocketClientTCP creates a new socket client configured for TCP connections
// to QEMU network interfaces. This method is used when QEMU is configured with
// TCP socket networking for packet injection and capture.
//
// The client is initialized with default settings and can be customized using
// functional options for timeout configuration and logging setup.
//
// Parameters:
//   - port: TCP port number for QEMU socket connection (1-65535)
//   - opts: Optional functional options for client customization
//
// Returns:
//   - *SocketClient: Configured socket client ready for TCP connections
//   - error: An error if the port number is invalid or options cannot be applied
//
// Example:
//
//	client, err := NewSocketClientTCP(8080, WithTimeout(10*time.Second))
//	if err != nil {
//	    log.Fatalf("Failed to create TCP socket client: %v", err)
//	}
func NewSocketClientTCP(port int, opts ...SocketClientOption) (*SocketClient, error) {
	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("invalid port number: %d", port)
	}

	sc := &SocketClient{
		inner: &socketClientInner{
			port:    port,
			timeout: 1 * time.Second, // default 1s timeout
		},
		log: zap.NewNop().Sugar(), // default noop logger
	}

	// Apply functional options
	for _, opt := range opts {
		if err := opt(sc); err != nil {
			return nil, fmt.Errorf("failed to apply option: %w", err)
		}
	}

	return sc, nil
}

// NewSocketClient creates a new socket client configured for Unix socket connections
// to QEMU network interfaces. This method provides the primary interface for
// packet injection and capture through Unix domain sockets.
//
// Unix socket connections offer better performance and lower latency compared to
// TCP sockets, making them ideal for high-throughput network testing scenarios.
//
// Parameters:
//   - socketPath: Path to the Unix socket file created by QEMU
//   - opts: Optional functional options for client customization
//
// Returns:
//   - *SocketClient: Configured socket client ready for Unix socket connections
//   - error: An error if the socket path is empty or options cannot be applied
//
// Example:
//
//	client, err := NewSocketClient("/tmp/qemu-socket.sock", SocketClientWithLog(logger))
//	if err != nil {
//	    log.Fatalf("Failed to create Unix socket client: %v", err)
//	}
func NewSocketClient(socketPath string, opts ...SocketClientOption) (*SocketClient, error) {
	if socketPath == "" {
		return nil, fmt.Errorf("socket path cannot be empty")
	}

	sc := &SocketClient{
		inner: &socketClientInner{
			socketPath: socketPath,
			timeout:    100 * time.Millisecond,
		},
		log: zap.NewNop().Sugar(), // default noop logger (will be replaced via WithLog)
	}

	// Apply functional options
	for _, opt := range opts {
		if err := opt(sc); err != nil {
			return nil, fmt.Errorf("failed to apply option: %w", err)
		}
	}

	return sc, nil
}

// Connect establishes a network connection to the QEMU socket interface with
// automatic retry logic and proper error handling. The method supports both
// TCP and Unix socket connections based on the client configuration.
//
// The connection process includes:
//   - Automatic detection of connection type (TCP vs Unix socket)
//   - Retry logic with exponential backoff for handling timing issues
//   - Proper error reporting and logging for debugging
//   - Connection state management to prevent duplicate connections
//
// The method attempts connection up to 10 times with 2-second intervals
// to accommodate QEMU startup timing and network interface availability.
//
// Returns:
//   - error: An error if connection cannot be established after all retry attempts
//
// Example:
//
//	if err := client.Connect(); err != nil {
//	    log.Fatalf("Failed to connect to QEMU socket: %v", err)
//	}
func (sc *SocketClient) Connect() error {
	// Lock to prevent concurrent connection attempts
	sc.inner.connMutex.Lock()
	defer sc.inner.connMutex.Unlock()

	// Check if already connected
	if sc.inner.conn != nil {
		return nil
	}

	var err error
	// Try to connect with retries
	for i := range 10 {
		if sc.inner.socketPath != "" {
			// Unix socket connection
			sc.inner.conn, err = net.Dial("unix", sc.inner.socketPath)
			if err == nil {
				sc.log.Debugf("Connected to Unix socket at %s", sc.inner.socketPath)
				return nil
			}
			sc.log.Warnf("Unix socket connection attempt %d failed: %v, retrying...", i+1, err)
		} else {
			// TCP socket connection to QEMU
			sc.inner.conn, err = net.Dial("tcp", fmt.Sprintf("localhost:%d", sc.inner.port))
			if err == nil {
				sc.log.Debugf("Connected to TCP socket on port %d", sc.inner.port)
				return nil
			}
			sc.log.Warnf("TCP connection attempt %d failed: %v, retrying...", i+1, err)
		}

		time.Sleep(2 * time.Second)
	}

	if sc.inner.socketPath != "" {
		return fmt.Errorf("failed to connect to Unix socket %s after 10 attempts: %w", sc.inner.socketPath, err)
	} else {
		return fmt.Errorf("failed to connect to TCP socket on port %d after 10 attempts: %w", sc.inner.port, err)
	}
}

// SendPacket transmits a raw network packet through the QEMU socket connection
// with proper length prefixing and timeout handling. The method implements the
// QEMU socket protocol by prefixing each packet with its length in network byte order.
//
// The transmission process includes:
//   - Connection state validation
//   - Write timeout configuration for reliable transmission
//   - Length prefix encoding in big-endian format
//   - Complete packet data transmission
//   - Comprehensive error handling and logging
//   - Optional dumping to file if dumpFilePaths is provided
//
// The packet format follows QEMU socket networking protocol:
//
//	[4-byte length][packet data]
//
// Parameters:
//   - packet: Raw packet bytes to transmit through the socket
//   - dumpPath: Path to dump file for recording socket data (empty string to skip dumping)
//
// Returns:
//   - error: An error if the connection is not established, timeout occurs, or transmission fails
//
// Example:
//
//	packetData := []byte{0x52, 0x54, 0x00, 0x6b, 0xff, 0xa1, ...} // Ethernet frame
//	if err := client.SendPacket(packetData, "/path/to/dump.file"); err != nil {
//	    log.Fatalf("Packet transmission failed: %v", err)
//	}
func (sc *SocketClient) SendPacket(packet []byte, dumpPath string) error {
	if sc.inner.conn == nil {
		return fmt.Errorf("not connected to socket")
	}

	// Create a buffer with the packet length in network byte order followed by the packet data
	packetWithLength := make([]byte, 4+len(packet))
	binary.BigEndian.PutUint32(packetWithLength, uint32(len(packet)))
	copy(packetWithLength[4:], packet)

	sc.log.Debugf("Sending packet with length prefix: % x", packetWithLength)

	// Write raw socket data to dump file if path is provided
	if err := writeToDumpFile(dumpPath, packetWithLength); err != nil {
		sc.log.Warnf("Failed to write to dump file: %v", err)
	}

	_, err := sc.writeFull(packetWithLength, sc.inner.timeout)
	if err != nil {
		return fmt.Errorf("failed to send packet: %w", err)
	}

	return nil
}

func (sc *SocketClient) SendPackets(packets [][]byte, dumpPath string) error {
	if sc.inner.conn == nil {
		return fmt.Errorf("not connected to socket")
	}

	if err := sc.inner.conn.SetWriteDeadline(time.Now().Add(sc.inner.timeout)); err != nil {
		return fmt.Errorf("failed to set write deadline: %w", err)
	}

	headerSize := binary.Size(uint32(0))
	// Evaluate buffer size
	size := 0
	for idx := range packets {
		size = size + headerSize + len(packets[idx])
	}
	// Create a buffer with the packet length in network byte order followed by the packet data
	packetWithLength := make([]byte, size)
	current := packetWithLength[0:]
	for idx := range packets {
		binary.BigEndian.PutUint32(current, uint32(len(packets[idx])))
		copy(current[headerSize:], packets[idx])
		current = current[len(packets[idx])+headerSize:]
	}

	sc.log.Debugf("Sending packets with length prefixes: % x", packetWithLength)

	// Write raw socket data to dump file if path is provided
	if err := writeToDumpFile(dumpPath, packetWithLength); err != nil {
		sc.log.Warnf("Failed to write to dump file: %v", err)
	}

	if _, err := sc.writeFull(packetWithLength, sc.inner.timeout); err != nil {
		return fmt.Errorf("failed to send packet: %w", err)
	}

	return nil
}

// ReceivePacket captures a network packet from the QEMU socket connection with
// MAC address filtering and timeout handling. The method implements the QEMU
// socket protocol by reading length-prefixed packets and filtering based on
// destination MAC address for test isolation.
//
// The reception process includes:
//   - Connection state validation and timeout configuration
//   - Length prefix parsing from network byte order
//   - Packet size validation to prevent buffer overflows
//   - Complete packet data reception
//   - MAC address-based filtering for test packet isolation
//   - Automatic packet parsing and validation
//   - Optional dumping to file if dumpFilePaths is provided
//
// The method continuously reads packets until it finds one with the correct
// destination MAC address matching the test framework's source MAC, ensuring
// proper packet isolation in multi-test scenarios.
//
// Parameters:
//   - timeout: Maximum time to wait for packet reception
//   - dumpPath: Path to dump file for recording socket data (empty string to skip dumping)
//
// Returns:
//   - []byte: Raw packet data with correct destination MAC address
//   - error: An error if connection fails, timeout occurs, or no matching packet is received
//
// Example:
//
//	packet, err := client.ReceivePacket(5 * time.Second, "/path/to/dump.file")
//	if err != nil {
//	    log.Fatalf("Packet reception failed: %v", err)
//	}
//	fmt.Printf("Received packet: %x", packet)
func (sc *SocketClient) ReceivePacket(timeout time.Duration, dumpPath string) ([]byte, error) {
	if sc.inner.conn == nil {
		return nil, fmt.Errorf("not connected to socket")
	}

	// Create packet parser for filtering
	parser := NewPacketParser()
	ourMAC := MustParseMAC(SrcMAC)

	// Keep reading packets until we find one with the correct SrcMAC
	for {
		err := sc.inner.conn.SetReadDeadline(time.Now().Add(timeout))
		if err != nil {
			return nil, fmt.Errorf("failed to set read deadline: %w", err)
		}

		// Read the packet length prefix (4 bytes)
		lengthPrefix, bytesRead, err := sc.readFullCount(4, timeout)
		if err != nil {
			if timeoutErr, ok := errors.AsType[net.Error](err); bytesRead == 0 && ok && timeoutErr.Timeout() {
				return nil, fmt.Errorf("failed to read packet length prefix: %w: %w", ErrCaptureTimeout, err)
			}
			return nil, fmt.Errorf("failed to read packet length prefix: %w", err)
		}
		sc.log.Debugf("Received packet length prefix: % x", lengthPrefix)

		packetLength := binary.BigEndian.Uint32(lengthPrefix)
		if packetLength > 9000 {
			return nil, fmt.Errorf("packet length %d exceeds maximum buffer size", packetLength)
		}

		// Read the packet data
		packetData, err := sc.readFull(int(packetLength), timeout)
		if err != nil {
			return nil, fmt.Errorf("failed to read packet data: %w", err)
		}
		sc.log.Debugf("Received packet data: % x", packetData)

		// Write raw socket data to dump file if path is provided (with length prefix)
		packetWithLength := make([]byte, 0, 4+len(packetData))
		packetWithLength = append(append(packetWithLength, lengthPrefix...), packetData...)
		if err := writeToDumpFile(dumpPath, packetWithLength); err != nil {
			sc.log.Warnf("Failed to write to dump file: %v", err)
		}

		// Parse the packet to check SrcMAC
		packetInfo, err := parser.ParsePacket(packetData)
		if err != nil {
			// If packet parsing fails, return it anyway (may be intentionally invalid)
			sc.log.Warnf("Failed to parse packet (may be intentionally invalid), returning anyway: %v", err)
			return packetData, nil
		}

		// Check if the packet has the correct SrcMAC
		if packetInfo.DstMAC.String() == ourMAC.String() {
			return packetData, nil
		}

		// Skip packets with incorrect SrcMAC
		sc.log.Debugf("Skipping packet with incorrect DstMAC: %s (expected: %s)", packetInfo.DstMAC, ourMAC)
	}
}

// SendAndReceivePacket transmits packet and waits for a single reply,
// returning the raw reply bytes.
//
// The wait is not retried on timeout: a late reply is far more likely than a
// lost one under a starved CI runner, and resending risks a duplicate packet
// through stateful modules. budget must be shared by every call in one
// subtest — see ReplyBudget for what that buys when replies are missing by
// construction. A missing reply returns a nil slice and a nil error, not an
// error, and surfaces later as a packet-count mismatch.
//
// Parameters:
//   - budget: Per-subtest pool debited only when a read times out
//   - packet: Raw packet bytes to transmit through the socket
//   - dumpPath: Path to dump file for recording socket data (empty string to skip dumping)
//
// Returns:
//   - []byte: Raw reply bytes, or nil if no reply arrived
//   - error: An error if the packet could not be sent, or the read failed for a reason other than a timeout
func (sc *SocketClient) SendAndReceivePacket(budget *ReplyBudget, packet []byte, dumpPath string) ([]byte, error) {
	if err := sc.SendPacket(packet, dumpPath); err != nil {
		return nil, err
	}

	timeout := ReadTimeout
	if budget.exhausted() {
		timeout = exhaustedReadTimeout
	}

	responseData, err := sc.ReceivePacket(timeout, dumpPath)
	if err != nil {
		if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
			budget.debit(timeout)
			return nil, nil
		}
		return nil, fmt.Errorf("failed to receive reply: %w", err)
	}

	return responseData, nil
}

// CaptureDuring collects replies until the action finishes and the socket goes idle.
//
// An unread output socket can stall QEMU while the action waits for the
// guest agent. The action must stop its senders before returning.
func (m *SocketClient) CaptureDuring(action func()) ([][]byte, error) {
	stop := make(chan struct{})
	done := make(chan struct{})
	var frames [][]byte
	var captureErr error
	go func() {
		defer close(done)
		for {
			frame, err := m.ReceivePacket(200*time.Millisecond, "")
			if errors.Is(err, ErrCaptureTimeout) {
				select {
				case <-stop:
					return
				default:
					continue
				}
			}
			if err != nil {
				captureErr = err
				return
			}
			frames = append(frames, frame)
		}
	}()
	func() {
		defer func() { close(stop); <-done }()
		action()
	}()
	return frames, captureErr
}

// ReceiveAllPackets receives all packets available on the socket within the timeout.
func (sc *SocketClient) ReceiveAllPackets(timeout time.Duration, dumpPath string) ([][]byte, error) {
	if sc.inner.conn == nil {
		return nil, fmt.Errorf("not connected to socket")
	}

	parser := NewPacketParser()
	ourMAC := MustParseMAC(SrcMAC)
	var packets [][]byte

	for {
		err := sc.inner.conn.SetReadDeadline(time.Now().Add(timeout))
		if err != nil {
			return packets, fmt.Errorf("failed to set read deadline: %w", err)
		}

		// Read the packet length prefix (4 bytes)
		lengthPrefix, err := sc.readFull(4, timeout)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				// Timeout is expected when no more packets
				break
			}
			return packets, fmt.Errorf("failed to read packet length prefix: %w", err)
		}

		packetLength := binary.BigEndian.Uint32(lengthPrefix)
		if packetLength > 9000 {
			return packets, fmt.Errorf("packet length %d exceeds maximum buffer size", packetLength)
		}

		// Read the packet data
		packetData, err := sc.readFull(int(packetLength), timeout)
		if err != nil {
			return packets, fmt.Errorf("failed to read packet data: %w", err)
		}

		// Write raw socket data to dump file
		packetWithLength := make([]byte, 0, 4+len(packetData))
		packetWithLength = append(append(packetWithLength, lengthPrefix...), packetData...)
		if err := writeToDumpFile(dumpPath, packetWithLength); err != nil {
			sc.log.Warnf("Failed to write to dump file: %v", err)
		}

		// Parse the packet to check DstMAC
		packetInfo, err := parser.ParsePacket(packetData)
		if err != nil {
			return nil, fmt.Errorf("failed to parse packet: %w", err)
		}

		// Check if the packet has the correct DstMAC
		if packetInfo.DstMAC.String() == ourMAC.String() {
			packets = append(packets, packetData)
			sc.log.Debugf("Received packet with correct DstMAC, total: %d", len(packets))
		} else {
			sc.log.Debugf("Skipping packet with incorrect DstMAC: %s (expected: %s)", packetInfo.DstMAC, ourMAC)
		}
	}

	return packets, nil
}

// ReceiveAllPacketsUnfiltered receives every packet observed on the socket
// during a fixed window of timeout, without the destination-MAC filtering
// ReceiveAllPackets applies.
//
// Solicited responses to injected traffic always carry the host's simulated
// MAC as destination, which is what that filter matches. Traffic the
// dataplane emits on its own initiative often addresses a multicast
// destination instead and would otherwise be silently dropped, so callers
// that need to observe unsolicited traffic must use this method.
//
// Unlike ReceiveAllPackets, which stops as soon as the link falls idle for
// timeout, this method always reads for the entire window: a source that
// emits periodic unsolicited traffic more often than timeout never falls
// idle, so an idle-based cutoff would never return.
func (sc *SocketClient) ReceiveAllPacketsUnfiltered(timeout time.Duration, dumpPath string) ([][]byte, error) {
	if sc.inner.conn == nil {
		return nil, fmt.Errorf("not connected to socket")
	}

	deadline := time.Now().Add(timeout)
	var packets [][]byte

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}

		// Read the packet length prefix (4 bytes)
		lengthPrefix, err := sc.readFull(4, remaining)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				// The capture window elapsed; stop reading.
				break
			}
			return packets, fmt.Errorf("failed to read packet length prefix: %w", err)
		}

		packetLength := binary.BigEndian.Uint32(lengthPrefix)
		if packetLength > 9000 {
			return packets, fmt.Errorf("packet length %d exceeds maximum buffer size", packetLength)
		}

		// Read the packet data. A timeout here means the window expired
		// mid-frame; the length prefix was already consumed from the reused
		// connection, so returning an error (rather than breaking) fails the
		// caller loudly instead of leaving the stream desynchronized for the
		// next receive.
		packetData, err := sc.readFull(int(packetLength), time.Until(deadline))
		if err != nil {
			return packets, fmt.Errorf("failed to read packet data: %w", err)
		}

		// Write raw socket data to dump file
		packetWithLength := make([]byte, 0, 4+len(packetData))
		packetWithLength = append(append(packetWithLength, lengthPrefix...), packetData...)
		if err := writeToDumpFile(dumpPath, packetWithLength); err != nil {
			sc.log.Warnf("Failed to write to dump file: %v", err)
		}

		packets = append(packets, packetData)
		sc.log.Debugf("Received unfiltered packet, total: %d", len(packets))
	}

	return packets, nil
}

// Close gracefully terminates the socket connection and releases associated
// network resources. This method should be called when the socket client is
// no longer needed to prevent resource leaks.
//
// The method safely handles cases where no connection is established and
// provides proper error reporting for connection closure failures.
//
// Returns:
//   - error: An error if connection closure fails, or nil if successful or no connection exists
//
// Example:
//
//	defer func() {
//	    if err := client.Close(); err != nil {
//	        log.Errorf("Failed to close socket connection: %v", err)
//	    }
//	}()
func (sc *SocketClient) Close() error {
	sc.inner.connMutex.Lock()
	defer sc.inner.connMutex.Unlock()

	if sc.inner.conn != nil {
		err := sc.inner.conn.Close()
		sc.inner.conn = nil // Make Close() idempotent - safe to call multiple times
		return err
	}
	return nil
}

// ResetConnection closes the existing connection and creates a new one.
// This ensures a clean stream with no buffered data from previous operations.
// This method is used for test isolation to prevent packet leakage between tests.
//
// The method:
//   - Closes any existing connection (discarding buffered data)
//   - Creates a new connection to the same socket
//   - Returns an error if reconnection fails
//
// Returns:
//   - error: An error if reconnection fails, or nil if successful
//
// Example:
//
//	if err := client.ResetConnection(); err != nil {
//	    log.Fatalf("Failed to reset connection: %v", err)
//	}
func (sc *SocketClient) ResetConnection() error {
	if err := sc.Close(); err != nil {
		sc.log.Debugf("Close error during reset (may be expected): %v", err)
	}
	return sc.Connect()
}

// GetSocketPort returns the TCP port number configured for this socket client.
// This method is useful for debugging and logging purposes, particularly when
// working with multiple socket clients on different ports.
//
// Returns:
//   - int: TCP port number, or 0 if the client is configured for Unix sockets
//
// Example:
//
//	port := client.GetSocketPort()
//	if port > 0 {
//	    log.Infof("Client configured for TCP port %d", port)
//	} else {
//	    log.Info("Client configured for Unix socket")
//	}
func (sc *SocketClient) GetSocketPort() int {
	return sc.inner.port
}

// WithLog creates a new SocketClient instance with a different logger
// while sharing the same underlying connection (inner state).
// This allows each test to have its own logging context while sharing
// the socket connection.
//
// Parameters:
//   - log: Logger to use for this client instance
//
// Returns:
//   - *SocketClient: A new socket client instance with the specified logger
//
// Example:
//
//	namedClient := client.WithLog(logger.Named("test1"))
func (sc *SocketClient) WithLog(log *zap.SugaredLogger) *SocketClient {
	return &SocketClient{
		inner: sc.inner, // Share the same inner state (connection)
		log:   log,
	}
}

// readFull reads exactly n bytes from the connection within the timeout.
// Returns an error if all bytes cannot be read before the deadline expires.
func (sc *SocketClient) readFull(n int, timeout time.Duration) ([]byte, error) {
	buf, _, err := sc.readFullCount(n, timeout)
	return buf, err
}

func (sc *SocketClient) readFullCount(n int, timeout time.Duration) ([]byte, int, error) {
	if sc.inner.conn == nil {
		return nil, 0, fmt.Errorf("not connected to socket")
	}

	if err := sc.inner.conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, 0, fmt.Errorf("failed to set read deadline: %w", err)
	}

	buf := make([]byte, n)
	bytesRead, err := io.ReadFull(sc.inner.conn, buf)
	if err != nil {
		return nil, bytesRead, err
	}
	return buf, bytesRead, nil
}

// writeFull writes all bytes in the buffer to the connection within the timeout.
// Returns an error if all bytes cannot be written before the deadline expires.
func (sc *SocketClient) writeFull(buf []byte, timeout time.Duration) (int, error) {
	if sc.inner.conn == nil {
		return 0, fmt.Errorf("not connected to socket")
	}

	err := sc.inner.conn.SetWriteDeadline(time.Now().Add(timeout))
	if err != nil {
		return 0, fmt.Errorf("failed to set write deadline: %w", err)
	}

	bytesWritten := 0

	for bytesWritten < len(buf) {
		nWritten, err := sc.inner.conn.Write(buf[bytesWritten:])
		if err != nil {
			if nWritten > 0 {
				// Partial write before error - report how much was written
				return bytesWritten + nWritten, fmt.Errorf("wrote %d/%d bytes before error: %w", bytesWritten+nWritten, len(buf), err)
			}
			return bytesWritten, err
		}
		bytesWritten += nWritten
	}

	return bytesWritten, nil
}
