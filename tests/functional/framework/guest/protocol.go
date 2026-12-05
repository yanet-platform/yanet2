package guest

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
)

// AgentError is a completed RPC rejection, distinct from a lost reply.
type AgentError struct {
	Class       string `json:"class"`
	Description string `json:"desc"`
}

func (m *AgentError) Error() string { return m.Class + ": " + m.Description }

type session struct {
	connection net.Conn
	reader     *bufio.Reader
}

func (m *session) synchronize() error {
	var bytes [8]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return err
	}
	nonce := binary.LittleEndian.Uint64(bytes[:]) & ((1 << 53) - 1)
	if _, err := m.connection.Write([]byte{0xff}); err != nil {
		return err
	}
	if err := m.send("guest-sync-delimited", map[string]any{"id": nonce}); err != nil {
		return err
	}
	// Every delimiter restarts framing, including one inside an unfinished reply.
	var frame []byte
	started := false
	for {
		value, err := m.reader.ReadByte()
		if err != nil {
			return err
		}
		if value == 0xff {
			frame = frame[:0]
			started = true
			continue
		}
		if !started {
			continue
		}
		if value == '\n' {
			var response struct {
				Return uint64 `json:"return"`
			}
			if json.Unmarshal(frame, &response) == nil && response.Return == nonce {
				return nil
			}
			started = false
			continue
		}
		if len(frame) >= 64<<10 {
			return errors.New("guest sync response exceeds limit")
		}
		frame = append(frame, value)
	}
}

func (m *session) send(command string, arguments any) error {
	return json.NewEncoder(m.connection).Encode(struct {
		Execute   string `json:"execute"`
		Arguments any    `json:"arguments,omitempty"`
	}{command, arguments})
}

func (m *session) line() ([]byte, error) {
	// QGA caps each captured output stream at 16 MiB, before base64 encoding.
	const limit = 48 << 20
	var line []byte
	for {
		fragment, err := m.reader.ReadSlice('\n')
		if len(line)+len(fragment) > limit {
			return nil, errors.New("guest agent response exceeds limit")
		}
		line = append(line, fragment...)
		if err == nil {
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}

func (m *session) call(command string, arguments, result any) error {
	if err := m.send(command, arguments); err != nil {
		return err
	}
	line, err := m.line()
	if err != nil {
		return err
	}
	var response struct {
		Return json.RawMessage `json:"return"`
		Error  *AgentError     `json:"error"`
	}
	if err := json.Unmarshal(line, &response); err != nil {
		return fmt.Errorf("decode %s: %w", command, err)
	}
	if response.Error != nil {
		return fmt.Errorf("%s: %w", command, response.Error)
	}
	if response.Return == nil {
		return fmt.Errorf("%s: missing response", command)
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(response.Return, result)
}
