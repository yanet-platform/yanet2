//go:build linux && (amd64 || arm64)

package helperproto

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// NewFile creates an anonymous transport file, inherited only by the helper.
func NewFile(name string) (*os.File, error) {
	descriptor, err := unix.MemfdCreate(name, unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(descriptor), name), nil
}

const (
	futexWait           = 0
	futexWake           = 1
	sleeping     uint32 = 1 << 31
	closed       uint32 = 1 << 30
	sequenceMask        = closed - 1
)

type doorbell struct {
	word uint32
}

func (m *doorbell) Publish(sequence uint32) {
	for {
		word := atomic.LoadUint32(&m.word)
		if atomic.CompareAndSwapUint32(&m.word, word, sequence|word&closed) {
			if word&sleeping != 0 {
				m.wake()
			}
			return
		}
	}
}

func (m *doorbell) Disconnect() {
	if atomic.OrUint32(&m.word, closed)&sleeping != 0 {
		m.wake()
	}
}

func (m *doorbell) Closed() bool { return atomic.LoadUint32(&m.word)&closed != 0 }

func (m *doorbell) wake() {
	unix.RawSyscall6(unix.SYS_FUTEX, uintptr(unsafe.Pointer(&m.word)), futexWake, 1, 0, 0, 0)
}

// Wait registers the sleeper in the same word as the sequence. A racing
// publication wakes it or changes that word before the kernel checks it.
func (m *doorbell) Wait(sequence uint32, deadline time.Time, prepared bool) error {
	spinLoads := 64
	if prepared {
		// Cover one worker round or callback on a peer running on another
		// core. With one available CPU the peer needs this one to run.
		spinLoads = 32768
	}
	if runtime.NumCPU() == 1 {
		spinLoads = 0
	}
	for range spinLoads {
		if atomic.LoadUint32(&m.word)&sequenceMask == sequence {
			return nil
		}
	}
	for {
		word := atomic.LoadUint32(&m.word)
		switch {
		case word&sequenceMask == sequence:
			return nil
		case word&closed != 0:
			return io.EOF
		}
		if !atomic.CompareAndSwapUint32(&m.word, word, word|sleeping) {
			continue
		}
		var timeout *unix.Timespec
		if !deadline.IsZero() {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return os.ErrDeadlineExceeded
			}
			value := unix.NsecToTimespec(remaining.Nanoseconds())
			timeout = &value
		}
		_, _, errno := unix.Syscall6(
			unix.SYS_FUTEX, uintptr(unsafe.Pointer(&m.word)), futexWait,
			uintptr(word|sleeping), uintptr(unsafe.Pointer(timeout)), 0, 0,
		)
		switch errno {
		case 0, unix.EAGAIN, unix.EINTR:
		case unix.ETIMEDOUT:
			return os.ErrDeadlineExceeded
		default:
			return errno
		}
	}
}

// Mailbox has one owner at a time. The first page never moves; the
// variable-size data after it may grow between handoffs.
type Mailbox struct {
	page     []byte
	header   *mailboxHeader
	file     *os.File
	payload  []byte
	sequence uint32
	op       Op
	// A missed reply leaves ownership with the peer, even if it replies later.
	terminal error
}

type mailboxHeader struct {
	// Each publisher writes its scalar command or result beside its sequence.
	Request     doorbell
	InlineRound bool
	_           [59]byte
	Reply       doorbell
	ReplyKind   replyKind
	Elapsed     int64
	// Written only by the helper, in space unused by legacy peers.
	HelperVersion int
	_             [40]byte
	Size          uint64
	ClientVersion int
}

type replyKind uint8

const (
	recordReply replyKind = iota + 1
	elapsedReply
)

// NewMailbox creates the client's command and reply area.
func NewMailbox() (*Mailbox, error) {
	file, err := NewFile("yanet-helper-mailbox")
	if err != nil {
		return nil, err
	}
	if err := file.Truncate(int64(os.Getpagesize())); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	// A mapped extent stays usable without a size syscall on every handoff.
	if _, err := unix.FcntlInt(file.Fd(), unix.F_ADD_SEALS, unix.F_SEAL_SHRINK); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return OpenMailbox(file)
}

// OpenMailbox takes ownership of an inherited file even if mapping fails.
func OpenMailbox(file *os.File) (*Mailbox, error) {
	page, err := mapFile(file, 0, os.Getpagesize(), false)
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return &Mailbox{
		page: page, header: (*mailboxHeader)(unsafe.Pointer(&page[0])), file: file,
		op: opUnknown,
	}, nil
}

// File returns the descriptor to inherit in the helper.
func (m *Mailbox) File() *os.File { return m.file }

// mapFile validates the file extent before mapping it. Only the current
// writer may grow it; an invalid received size must never cause a SIGBUS.
func mapFile(file *os.File, offset int64, size int, grow bool) ([]byte, error) {
	if size == 0 {
		return nil, nil
	}
	if size < 0 || int64(size) > math.MaxInt64-offset {
		return nil, errors.New("shared extent exceeds address space")
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if end := offset + int64(size); end > info.Size() {
		if !grow {
			return nil, fmt.Errorf("shared extent ends at %d, file size %d", end, info.Size())
		}
		if err := file.Truncate(end); err != nil {
			return nil, err
		}
	}
	return unix.Mmap(int(file.Fd()), offset, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
}

func unmap(mapping []byte) error {
	if len(mapping) == 0 {
		return nil
	}
	return unix.Munmap(mapping)
}

// Close releases the mailbox after the peer-exit observer has stopped.
func (m *Mailbox) Close() error {
	return errors.Join(unmap(m.payload), unmap(m.page), m.File().Close())
}

// ClientExited interrupts the helper's wait for a request.
func (m *Mailbox) ClientExited() { m.header.Request.Disconnect() }

// HelperExited interrupts the client's wait for a reply.
func (m *Mailbox) HelperExited() { m.header.Reply.Disconnect() }

func (m *Mailbox) next() uint32 {
	m.sequence = (m.sequence + 1) & sequenceMask
	return m.sequence
}

// Call publishes a typed request and consumes its reply under one ownership.
// The request writer may run more than once if the mailbox must grow.
func (m *Mailbox) Call(request Request, marks []Range, timeout time.Duration) error {
	if err := m.write(request.Opcode(), false, func(message *Message) {
		request.Write(message)
		Put(message, &message.Marks, marks)
	}); err != nil {
		return err
	}
	if err := m.exchange(false, timeout); err != nil {
		return err
	}
	return m.readReply(&request)
}

func (m *Mailbox) reserve(size int, grow bool) error {
	if size <= len(m.payload) {
		return nil
	}
	if grow && size < math.MaxInt/2 {
		size = max(size, os.Getpagesize(), 2*len(m.payload))
	}
	if err := unmap(m.payload); err != nil {
		return err
	}
	var err error
	m.payload, err = mapFile(m.file, int64(os.Getpagesize()), size, grow)
	return err
}

func (m *Mailbox) write(op Op, reply bool, fill func(*Message)) error {
	for needed := os.Getpagesize(); ; {
		if !reply {
			if err := m.checkPeer(); err != nil {
				return err
			}
		}
		if err := m.reserve(needed, true); err != nil {
			return err
		}
		size, version, err := fillMessage(m.payload, op, reply, fill)
		if err != nil {
			return err
		}
		if size <= len(m.payload) {
			m.header.Size = uint64(size)
			if reply {
				m.header.HelperVersion = version
			} else {
				m.header.ClientVersion = version
			}
			return nil
		}
		needed = size
	}
}

func fillMessage(data []byte, op Op, reply bool, fill func(*Message)) (int, int, error) {
	end := fixedEnd(op, reply)
	clear(data[:end])
	m := Message{
		messageHeader: (*messageHeader)(unsafe.Pointer(&data[0])),
		data:          data, end: end, Version: Version,
	}
	m.op = op
	m.reply = reply
	if fill != nil {
		fill(&m)
	}
	return m.end, m.Version, m.Err
}

func fixedEnd(op Op, reply bool) int {
	if reply {
		return headerSize + commands[op].OutputSize
	}
	return headerSize + commands[op].InputSize
}

// Read borrows a checked view of the current publication.
func (m *Mailbox) Read() (*Message, error) {
	m.op = opUnknown
	message, err := m.read(false)
	if err != nil && m.op == opUnknown {
		m.terminal = err
	}
	return message, err
}

func (m *Mailbox) read(reply bool) (*Message, error) {
	size := m.header.Size
	if size < uint64(headerSize) || size > math.MaxInt {
		return nil, errors.New("invalid shared message size")
	}
	if err := m.reserve(int(size), false); err != nil {
		return nil, err
	}
	header := (*messageHeader)(unsafe.Pointer(&m.payload[0]))
	version := m.header.HelperVersion
	if !reply {
		var err error
		m.op, err = requestOpcode(header)
		if err != nil {
			return nil, err
		}
		version = m.header.ClientVersion
	}
	end := fixedEnd(header.Opcode(), reply)
	if uint64(end) > size {
		return nil, errors.New("short shared message body")
	}
	return &Message{
		messageHeader: header,
		Version:       version,
		data:          m.payload[:size], end: end, remaining: uintptr(size) - uintptr(end),
	}, nil
}

// RewrittenRound sends only the notification and reads the worker's duration.
// Only a refusal needs the full reply record.
func (m *Mailbox) RewrittenRound(timeout time.Duration) (time.Duration, error) {
	if err := m.exchange(true, timeout); err != nil {
		return 0, err
	}
	if m.header.ReplyKind == elapsedReply {
		if elapsed := m.header.Elapsed; elapsed >= 0 {
			return time.Duration(elapsed), nil
		}
		m.terminal = errors.New("negative elapsed time in inline reply")
		return 0, m.terminal
	}
	return 0, m.readReply(nil)
}

// ErrRefused marks a well-formed negative reply; the next exchange may proceed.
var ErrRefused = errors.New("dataplane helper refused the request")

type refusal struct {
	text  string
	errno syscall.Errno
}

func (m refusal) Error() string        { return m.text }
func (m refusal) Is(target error) bool { return target == ErrRefused }
func (m refusal) Unwrap() error {
	if m.errno == 0 {
		return nil
	}
	return m.errno
}

// Refuse retains the diagnostic and underlying errno on the wire.
func Refuse(err error) func(*Message) {
	return func(m *Message) {
		m.refused = true
		m.String(&m.ErrorText, err.Error())
		if errno, ok := errors.AsType[syscall.Errno](err); ok {
			m.Errno = uint64(errno)
		}
	}
}

// DecodeReply consumes a successful result or returns the worker's refusal.
// An inline round reaching the mailbox must carry a refusal.
func (m *Message) DecodeReply(request *Request) error {
	expected := opRewrittenRound
	if request != nil {
		expected = request.Opcode()
	}
	if !m.Matches(expected, true) {
		return errors.New("unexpected reply direction or opcode")
	}
	text := string(Get(m, &m.ErrorText))
	switch {
	case m.Err != nil:
		return m.Err
	case m.refused && text != "":
		return refusal{text, syscall.Errno(m.Errno)}
	case request == nil || m.refused || text != "" || m.Errno != 0:
		return errors.New("invalid refusal record")
	default:
		request.Consume(m)
		return m.Err
	}
}

// Decode the refusal once, while the client owns the publication. A malformed
// reply ends the exchange; a well-formed refusal leaves the helper usable.
func (m *Mailbox) readReply(request *Request) error {
	if request != nil && request.Opcode() == OpStart && m.header.HelperVersion != Version {
		m.terminal = fmt.Errorf("dataplane helper protocol version %d, want %d: %w", m.header.HelperVersion, Version, syscall.EPROTONOSUPPORT)
		return m.terminal
	}
	if m.header.ReplyKind != recordReply {
		m.terminal = errors.New("expected a shared reply record")
		return m.terminal
	}
	reply, err := m.read(true)
	if err == nil {
		err = reply.DecodeReply(request)
		if errors.Is(err, ErrRefused) {
			return err
		}
	}
	m.terminal = err
	return err
}

func (m *Mailbox) checkPeer() error {
	if m.terminal == nil && m.header.Reply.Closed() {
		m.terminal = io.EOF
	}
	return m.terminal
}

func (m *Mailbox) exchange(inlineRound bool, timeout time.Duration) error {
	if err := m.checkPeer(); err != nil {
		return err
	}
	m.header.InlineRound = inlineRound
	sequence := m.next()
	m.header.Request.Publish(sequence)
	if err := m.header.Reply.Wait(sequence, time.Now().Add(timeout), inlineRound); err != nil {
		m.terminal = err
		return err
	}
	return nil
}

// ReadStartup checks the published version before reading any relative fields.
func (m *Mailbox) ReadStartup() (*Message, error) {
	if m.header.InlineRound {
		m.op = opUnknown
		return nil, errors.New("expected startup request")
	}
	if version := m.header.ClientVersion; version != Version {
		m.op = OpStart
		return nil, fmt.Errorf("dataplane client protocol version %d, want %d: %w", version, Version, syscall.EPROTONOSUPPORT)
	}
	return m.Read()
}

// WaitRequest reports whether the client asked for a prepared round. The
// shared batch carries all inputs, including any fresh sanitizer marks.
func (m *Mailbox) WaitRequest(prepared bool) (bool, error) {
	if m.terminal != nil {
		return false, m.terminal
	}
	if err := m.header.Request.Wait(m.next(), time.Time{}, prepared); err != nil {
		return false, err
	}
	m.op = opUnknown
	if m.header.InlineRound {
		m.op = opRewrittenRound
	}
	return m.header.InlineRound, nil
}

// RespondElapsed completes a successful inline round.
func (m *Mailbox) RespondElapsed(elapsed time.Duration) {
	m.header.ReplyKind = elapsedReply
	m.header.Elapsed = int64(elapsed)
	m.header.Reply.Publish(m.sequence)
}

// Respond hands the mailbox back to the client.
func (m *Mailbox) Respond(fill func(*Message)) error {
	if m.terminal != nil {
		return m.terminal
	}
	if m.op == opUnknown {
		return errors.New("cannot reply to an unidentified request")
	}
	if err := m.write(m.op, true, fill); err != nil {
		return err
	}
	m.header.ReplyKind = recordReply
	m.header.Reply.Publish(m.sequence)
	return nil
}
