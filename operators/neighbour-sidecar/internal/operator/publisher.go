package operator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/readiness"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	readinesspb "github.com/yanet-platform/yanet2/common/readinesspb/v1"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
	operatorpb "github.com/yanet-platform/yanet2/operators/route/operatorpb/v1"
)

// publicationScope is ready once the receiver acknowledged a publication.
const publicationScope = "publication"

type publisherTarget struct {
	Name       string
	Connection *grpc.ClientConn
	Client     operatorpb.NeighbourServiceClient
}

// Publisher replaces one table through alternate transports to the same receiver.
type Publisher struct {
	targets         []publisherTarget
	tableName       string
	defaultPriority uint32
	timeout         time.Duration
	tracker         *readiness.Tracker
}

type publisherOptions struct {
	Log *zap.Logger
}

func newPublisherOptions() *publisherOptions {
	return &publisherOptions{Log: zap.NewNop()}
}

// PublisherOption configures NewPublisher.
type PublisherOption func(*publisherOptions)

// WithPublisherLog sets the logger for the gateway connections, which log
// client certificate rotation.
func WithPublisherLog(log *zap.Logger) PublisherOption {
	return func(o *publisherOptions) {
		o.Log = log
	}
}

// NewPublisher opens lazy connections using the common gateway TLS settings
// and reports acknowledged publications to the tracker.
func NewPublisher(cfg *Config, tracker *readiness.Tracker, options ...PublisherOption) (*Publisher, error) {
	opts := newPublisherOptions()
	for _, o := range options {
		o(opts)
	}

	m := &Publisher{
		tableName:       cfg.TableName.Unwrap(),
		defaultPriority: cfg.DefaultPriority,
		timeout:         cfg.PublishTimeout.Unwrap(),
		tracker:         tracker,
	}
	for _, gateway := range cfg.Gateways {
		connection, err := operator.DialGateway(gateway,
			xgrpc.WithCertificateStoreLog(opts.Log.With(zap.String("gateway", gateway.Name))),
		)
		if err != nil {
			return nil, errors.Join(err, m.Close())
		}
		m.targets = append(m.targets, publisherTarget{
			Name: gateway.Name, Connection: connection,
			Client: operatorpb.NewNeighbourServiceClient(connection),
		})
	}
	return m, nil
}

// Apply sends the complete observation and creates its source when absent.
//
// The reconciler serializes calls and retries failed publications. Repeating
// the whole snapshot also recovers from a lost response or receiver restart.
// The first acknowledged publication makes the sidecar ready, and later
// failures leave it so.
func (m *Publisher) Apply(ctx context.Context, snapshot Observation) error {
	request := &operatorpb.SwapNeighboursRequest{
		Table:   m.tableName,
		Entries: neighbourEntriesToProto(snapshot.Entries),
		Links:   map[int32]string{},
	}
	for index, device := range snapshot.Links.Iter() {
		request.Links[int32(index)] = device
	}
	var failures error
	for _, target := range m.targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		attempt, cancel := context.WithTimeout(ctx, m.timeout)
		_, err := target.Client.SwapNeighbours(attempt, request)
		if status.Code(err) == codes.NotFound {
			_, err = target.Client.CreateTable(attempt, &operatorpb.CreateNeighbourTableRequest{
				Name: m.tableName, DefaultPriority: m.defaultPriority,
			})
			if err == nil {
				_, err = target.Client.SwapNeighbours(attempt, request)
			}
		}
		cancel()
		if err == nil {
			m.tracker.Set(publicationScope, readinesspb.State_STATE_READY)
			return nil
		}
		failures = errors.Join(failures, fmt.Errorf("gateway %q: %w", target.Name, err))
	}
	return failures
}

func neighbourEntriesToProto(snapshot neigh.NexthopCacheView) []*operatorpb.NeighbourEntry {
	neighbours := make([]*operatorpb.NeighbourEntry, 0, snapshot.Len())
	for entry := range snapshot.Entries() {
		neighbours = append(
			neighbours,
			&operatorpb.NeighbourEntry{
				NextHop:      commonpb.NewIPAddressFromAddr(entry.NextHop),
				LinkAddr:     commonpb.NewMACAddressEUI48(entry.HardwareRoute.DestinationMAC),
				HardwareAddr: commonpb.NewMACAddressEUI48(entry.HardwareRoute.SourceMAC),
				State:        operatorpb.NeighbourState(entry.State),
				UpdatedAt:    entry.UpdatedAt.Unix(),
				Priority:     entry.Priority,
				Device:       entry.HardwareRoute.Device,
				Ifindex:      int32(entry.Ifindex),
			},
		)
	}
	return neighbours
}

// Close releases all outgoing connections.
func (m *Publisher) Close() error {
	var failures error
	for _, target := range m.targets {
		failures = errors.Join(failures, target.Connection.Close())
	}
	return failures
}
