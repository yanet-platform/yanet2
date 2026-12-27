package operator

import (
	"cmp"
	"context"
	"errors"
	"net/netip"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
	operatorfb "github.com/yanet-platform/yanet2/operators/route/operatorfb/v1"
)

const defaultStaticTable = "static"

// Every successful mutation of a given kind has the same empty reply.
var (
	tableCreated      = neighbourReply[operatorfb.CreateNeighbourTableResponse](&operatorfb.CreateNeighbourTableResponseT{})
	tableUpdated      = neighbourReply[operatorfb.UpdateNeighbourTableResponse](&operatorfb.UpdateNeighbourTableResponseT{})
	tableRemoved      = neighbourReply[operatorfb.RemoveNeighbourTableResponse](&operatorfb.RemoveNeighbourTableResponseT{})
	neighboursUpdated = neighbourReply[operatorfb.UpdateNeighboursResponse](&operatorfb.UpdateNeighboursResponseT{})
	neighboursRemoved = neighbourReply[operatorfb.RemoveNeighboursResponse](&operatorfb.RemoveNeighboursResponseT{})
	neighboursSwapped = neighbourReply[operatorfb.SwapNeighboursResponse](&operatorfb.SwapNeighboursResponseT{})
)

func neighbourReply[Root any](message interface {
	Pack(*flatbuffers.Builder) flatbuffers.UOffsetT
}) *xgrpc.FlatBuffer[Root] {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish(message.Pack(builder))
	return xgrpc.TakeFlatBuffer[Root](builder)
}

// NeighbourService implements the operator-owned NeighbourService
// surface.
//
// Mutations reach the reconcile loop through the neighbour table, which
// wakes it only when the merged forwarding information changes.
type NeighbourService struct {
	operatorfb.UnimplementedNeighbourServiceServer

	neighTable *neigh.NeighTable
	onSnapshot func()
}

// NeighbourServiceOption configures complete-observation reporting.
type NeighbourServiceOption func(*NeighbourService)

// WithNeighbourServiceOnSnapshot reports each accepted complete observation.
//
// Identical and empty publications also confirm receiver freshness.
func WithNeighbourServiceOnSnapshot(onSnapshot func()) NeighbourServiceOption {
	return func(m *NeighbourService) {
		m.onSnapshot = onSnapshot
	}
}

// NewNeighbourService constructs a NeighbourService bound to the
// supplied neighbour table.
func NewNeighbourService(neighTable *neigh.NeighTable, options ...NeighbourServiceOption) *NeighbourService {
	m := &NeighbourService{
		neighTable: neighTable,
	}
	for _, option := range options {
		option(m)
	}
	return m
}

func (m *NeighbourService) List(
	ctx context.Context,
	req *operatorfb.ListNeighboursRequest,
) (*xgrpc.FlatBuffer[operatorfb.ListNeighboursResponse], error) {
	table := string(req.TableName())

	var view neigh.NexthopCacheView
	if table == "" {
		view = m.neighTable.View()
	} else {
		var ok bool
		view, ok = m.neighTable.SourceView(table)
		if !ok {
			return nil, status.Errorf(codes.NotFound, "table %q not found", table)
		}
	}

	return operatorfb.NewListNeighboursResponse(table, view), nil
}

func (m *NeighbourService) CreateTable(
	ctx context.Context,
	req *operatorfb.CreateNeighbourTableRequest,
) (*xgrpc.FlatBuffer[operatorfb.CreateNeighbourTableResponse], error) {
	if _, err := m.neighTable.CreateSource(string(req.Name()), req.DefaultPriority(), false); err != nil {
		code := codes.Internal
		if errors.Is(err, neigh.ErrSourceExists) {
			code = codes.AlreadyExists
		}
		return nil, status.Errorf(code, "failed to create neighbour table: %v", err)
	}
	return tableCreated, nil
}

func (m *NeighbourService) UpdateTable(
	ctx context.Context,
	req *operatorfb.UpdateNeighbourTableRequest,
) (*xgrpc.FlatBuffer[operatorfb.UpdateNeighbourTableResponse], error) {
	if err := m.neighTable.UpdateSource(string(req.Name()), req.DefaultPriority()); err != nil {
		code := codes.Internal
		if errors.Is(err, neigh.ErrSourceNotFound) {
			code = codes.NotFound
		}
		return nil, status.Errorf(code, "failed to update neighbour table: %v", err)
	}
	return tableUpdated, nil
}

func (m *NeighbourService) RemoveTable(
	ctx context.Context,
	req *operatorfb.RemoveNeighbourTableRequest,
) (*xgrpc.FlatBuffer[operatorfb.RemoveNeighbourTableResponse], error) {
	if err := m.neighTable.DeleteSource(string(req.Name())); err != nil {
		code := codes.Internal
		switch {
		case errors.Is(err, neigh.ErrSourceNotFound):
			code = codes.NotFound
		case errors.Is(err, neigh.ErrBuiltInSource):
			code = codes.FailedPrecondition
		}
		return nil, status.Errorf(code, "failed to remove neighbour table: %v", err)
	}
	return tableRemoved, nil
}

func (m *NeighbourService) ListTables(
	ctx context.Context,
	req *operatorfb.ListNeighbourTablesRequest,
) (*xgrpc.FlatBuffer[operatorfb.ListNeighbourTablesResponse], error) {
	sources := m.neighTable.ListSources()

	builder := flatbuffers.NewBuilder(0)
	tables := make([]flatbuffers.UOffsetT, 0, len(sources))
	for _, source := range sources {
		name := builder.CreateString(source.Name)
		operatorfb.NeighbourTableInfoStart(builder)
		operatorfb.NeighbourTableInfoAddName(builder, name)
		operatorfb.NeighbourTableInfoAddDefaultPriority(builder, source.DefaultPriority)
		operatorfb.NeighbourTableInfoAddEntryCount(builder, int64(source.EntryCount))
		operatorfb.NeighbourTableInfoAddBuiltIn(builder, source.BuiltIn)
		tables = append(tables, operatorfb.NeighbourTableInfoEnd(builder))
	}
	offset := builder.CreateVectorOfTables(tables)
	operatorfb.ListNeighbourTablesResponseStart(builder)
	operatorfb.ListNeighbourTablesResponseAddTables(builder, offset)
	builder.Finish(operatorfb.ListNeighbourTablesResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[operatorfb.ListNeighbourTablesResponse](builder), nil
}

func (m *NeighbourService) UpdateNeighbours(
	ctx context.Context,
	req *operatorfb.UpdateNeighboursRequest,
) (*xgrpc.FlatBuffer[operatorfb.UpdateNeighboursResponse], error) {
	table := cmp.Or(string(req.TableName()), defaultStaticTable)

	entries, err := req.ToNeighbourEntries()
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := m.neighTable.Add(table, entries); err != nil {
		code := codes.Internal
		if errors.Is(err, neigh.ErrSourceNotFound) {
			code = codes.NotFound
		}
		return nil, status.Errorf(code, "failed to add neighbours: %v", err)
	}

	return neighboursUpdated, nil
}

func (m *NeighbourService) RemoveNeighbours(
	ctx context.Context,
	req *operatorfb.RemoveNeighboursRequest,
) (*xgrpc.FlatBuffer[operatorfb.RemoveNeighboursResponse], error) {
	table := cmp.Or(string(req.TableName()), defaultStaticTable)

	addresses := make([]netip.Addr, req.NextHopsLength())
	var nextHop commonfb.IPAddress
	for idx := range addresses {
		req.NextHops(&nextHop, idx)
		address, err := nextHop.ToAddr()
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "next_hops[%d]: %v", idx, err)
		}
		addresses[idx] = address
	}

	if err := m.neighTable.Remove(table, addresses); err != nil {
		code := codes.Internal
		if errors.Is(err, neigh.ErrSourceNotFound) {
			code = codes.NotFound
		}
		return nil, status.Errorf(code, "failed to remove neighbours: %v", err)
	}

	return neighboursRemoved, nil
}

// SwapNeighbours validates a complete observation before replacing its table.
//
// The response acknowledges the table replacement; FIB application follows
// asynchronously when the merged forwarding information changes.
func (m *NeighbourService) SwapNeighbours(
	ctx context.Context,
	req *operatorfb.SwapNeighboursRequest,
) (*xgrpc.FlatBuffer[operatorfb.SwapNeighboursResponse], error) {
	entries, err := req.ToNeighbourEntries()
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := m.neighTable.SwapSourceContext(ctx, string(req.TableName()), entries); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, status.FromContextError(err).Err()
		}
		return nil, status.Errorf(codes.NotFound, "failed to swap neighbours: %v", err)
	}
	if m.onSnapshot != nil {
		m.onSnapshot()
	}
	return neighboursSwapped, nil
}
