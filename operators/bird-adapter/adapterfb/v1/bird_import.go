package adapterfb

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"time"
	"unicode/utf8"

	"github.com/c2h5oh/datasize"
	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/operators/bird-adapter/internal/bird"
)

// Reserve room for a typical dual-stack import with its name, two Unix
// socket paths and both tables. Longer socket lists grow on demand.
const importBufferSize = 256

func NewSetupConfigRequest(name string, config *ImportConfigT) *xgrpc.FlatBuffer[SetupConfigRequest] {
	builder := flatbuffers.NewBuilder(importBufferSize)
	builder.Finish((&SetupConfigRequestT{Name: name, Config: config}).Pack(builder))
	return xgrpc.TakeFlatBuffer[SetupConfigRequest](builder)
}

var listSessionsRequest = func() []byte {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&ListSessionsRequestT{}).Pack(builder))
	return builder.FinishedBytes()
}()

func NewListSessionsRequest() *xgrpc.FlatBuffer[ListSessionsRequest] {
	return xgrpc.WrapFlatBuffer[ListSessionsRequest](listSessionsRequest)
}

// SessionListBuilder reuses the control loop's table offsets while each
// response owns its bytes. The zero value is ready for the first list.
type SessionListBuilder struct {
	builder flatbuffers.Builder
	offsets []flatbuffers.UOffsetT
}

func (m *SessionListBuilder) Start(count int) {
	m.builder.Bytes = make([]byte, importBufferSize*max(1, count))
	m.builder.Reset()
	m.offsets = m.offsets[:0]
}

func (m *SessionListBuilder) Add(session *SessionInfoT) {
	m.offsets = append(m.offsets, session.Pack(&m.builder))
}

func (m *SessionListBuilder) Finish() *xgrpc.FlatBuffer[ListSessionsResponse] {
	builder := &m.builder
	sessions := builder.CreateVectorOfTables(m.offsets)
	ListSessionsResponseStart(builder)
	ListSessionsResponseAddSessions(builder, sessions)
	builder.Finish(ListSessionsResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ListSessionsResponse](builder)
}

func (m *SetupConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	if err := commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen); err != nil {
		return err
	}
	var config ImportConfig
	if m.Config(&config) == nil {
		return errors.New("config is required")
	}
	if err := config.Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return nil
}

func (m *ImportConfig) Validate() error {
	if m.SocketsLength() == 0 {
		return errors.New("sockets must contain at least one socket")
	}
	for idx := range m.SocketsLength() {
		if !utf8.Valid(m.Sockets(idx)) {
			return fmt.Errorf("sockets[%d] must be valid UTF-8", idx)
		}
	}
	if !utf8.Valid(m.LogLevel()) {
		return errors.New("log_level must be valid UTF-8")
	}
	if m.DumpThreshold() < 0 {
		return fmt.Errorf("dump_threshold %d must not be negative", m.DumpThreshold())
	}
	if m.DumpTimeout() < 0 {
		return fmt.Errorf("dump_timeout %d must not be negative", m.DumpTimeout())
	}
	// The BIRD export stream encodes the chunk size in 32 bits.
	if m.ParserBufSize() > math.MaxUint32 {
		return fmt.Errorf("parser_buf_size %d must be in range 0..%d", m.ParserBufSize(), math.MaxUint32)
	}
	return nil
}

// ToConfig copies the socket paths for an import that outlives its request.
func (m *ImportConfig) ToConfig() *bird.Config {
	config := bird.DefaultConfig()
	config.Sockets = make([]string, m.SocketsLength())
	for idx := range config.Sockets {
		config.Sockets[idx] = string(m.Sockets(idx))
	}
	config.ParserBufSize = cmp.Or(datasize.ByteSize(m.ParserBufSize()), config.ParserBufSize)
	config.DumpThreshold = cmp.Or(int(m.DumpThreshold()), config.DumpThreshold)
	config.DumpTimeout = cmp.Or(time.Duration(m.DumpTimeout()), config.DumpTimeout)
	return config
}
