package replay_test

import (
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/gopacket/gopacket/pcapgo"
)

// maxFrameLength is the longest frame a packet holds: its length is a
// 16-bit field of the descriptor.
const maxFrameLength = 65535

// frame is one captured packet and the device it enters.
type frame struct {
	Data     []byte
	Captured time.Time
	DeviceID uint16
}

// packetSource is what both capture file readers expose.
type packetSource interface {
	LinkType() layers.LinkType
	Next() ([]byte, gopacket.CaptureInfo, error)
}

// readCapture reads the packets of a capture file into memory.
//
// Both the classic capture format and the next generation one are read, of
// Ethernet frames only: the dataplane starts at the Ethernet header. A
// frame longer than a packet holds is skipped and counted, as a receive
// drops a frame its buffer cannot carry. A limit is checked before the
// next record is read, so nothing after the packets asked for can fail
// the read.
func readCapture(path string, limit int) (frames []frame, skipped []error, err error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open capture %s: %w", path, err)
	}
	defer file.Close()

	reader, err := pcapgo.NewReader(file)
	if err != nil {
		if _, seekErr := file.Seek(0, io.SeekStart); seekErr != nil {
			return nil, nil, fmt.Errorf("read capture %s: %w", path, err)
		}
		nextGeneration, ngErr := pcapgo.NewNgReader(file, pcapgo.DefaultNgReaderOptions)
		if ngErr != nil {
			return nil, nil, fmt.Errorf(
				"read capture header %s: neither a capture (%s) nor a next generation capture (%s)",
				path, err, ngErr,
			)
		}
		return readPackets(&ngSource{nextGeneration}, path, limit)
	}
	return readPackets(&pcapSource{reader}, path, limit)
}

type pcapSource struct {
	reader *pcapgo.Reader
}

func (m *pcapSource) LinkType() layers.LinkType { return m.reader.LinkType() }

func (m *pcapSource) Next() ([]byte, gopacket.CaptureInfo, error) {
	return m.reader.ReadPacketData()
}

type ngSource struct {
	reader *pcapgo.NgReader
}

func (m *ngSource) LinkType() layers.LinkType { return m.reader.LinkType() }

func (m *ngSource) Next() ([]byte, gopacket.CaptureInfo, error) {
	// The reader lends its buffer until the next read, so the frame is
	// copied out: it stays alive for the whole replay.
	data, info, err := m.reader.ZeroCopyReadPacketData()
	if err != nil {
		return nil, info, err
	}
	return append([]byte(nil), data...), info, nil
}

func readPackets(source packetSource, path string, limit int) (frames []frame, skipped []error, err error) {
	if source.LinkType() != layers.LinkTypeEthernet {
		return nil, nil, fmt.Errorf("capture %s holds %s, want Ethernet frames", path, source.LinkType())
	}
	for {
		if limit > 0 && len(frames) >= limit {
			return frames, skipped, nil
		}
		data, info, readErr := source.Next()
		if errors.Is(readErr, io.EOF) {
			return frames, skipped, nil
		}
		if readErr != nil {
			return nil, nil, fmt.Errorf("read capture %s: %w", path, readErr)
		}
		if len(data) > maxFrameLength {
			skipped = append(skipped, fmt.Errorf("packet %d is %d bytes long", len(frames)+len(skipped)+1, len(data)))
			continue
		}
		frames = append(frames, frame{Data: data, Captured: info.Timestamp})
	}
}
