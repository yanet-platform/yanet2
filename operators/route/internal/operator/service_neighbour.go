package operator

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
	"github.com/yanet-platform/yanet2/operators/route/operatorpb/v1"
)

const defaultStaticTable = "static"

// NeighbourService implements the operator-owned NeighbourService
// surface.
//
// Mutations reach the reconcile loop through the neighbour table, which
// wakes it when merged hardware routes or source link bindings change.
type NeighbourService struct {
	operatorpb.UnimplementedNeighbourServiceServer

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
	req *operatorpb.ListNeighboursRequest,
) (*operatorpb.ListNeighboursResponse, error) {
	table := req.GetTable()

	var view neigh.NexthopCacheView
	if table == "" {
		view = m.neighTable.View()
	} else {
		v, ok := m.neighTable.SourceView(table)
		if !ok {
			return nil, status.Errorf(codes.NotFound, "table %q not found", table)
		}
		view = v
	}

	neighbours := make([]*operatorpb.NeighbourEntry, 0, view.Len())
	for entry := range view.Entries() {
		source := entry.Source
		if source == "" {
			source = table
		}

		neighbours = append(
			neighbours,
			&operatorpb.NeighbourEntry{
				NextHop:      commonpb.NewIPAddressFromAddr(entry.NextHop),
				LinkAddr:     commonpb.NewMACAddressEUI48(entry.HardwareRoute.DestinationMAC),
				HardwareAddr: commonpb.NewMACAddressEUI48(entry.HardwareRoute.SourceMAC),
				State:        operatorpb.NeighbourState(entry.State),
				UpdatedAt:    entry.UpdatedAt.Unix(),
				Source:       source,
				Priority:     entry.Priority,
				Device:       entry.HardwareRoute.Device,
				Ifindex:      int32(entry.Ifindex),
			},
		)
	}

	return &operatorpb.ListNeighboursResponse{
		Neighbours: neighbours,
	}, nil
}

func (m *NeighbourService) CreateTable(
	ctx context.Context,
	req *operatorpb.CreateNeighbourTableRequest,
) (*operatorpb.CreateNeighbourTableResponse, error) {
	if _, err := m.neighTable.CreateSource(req.GetName(), req.GetDefaultPriority(), false); err != nil {
		code := codes.Internal
		if errors.Is(err, neigh.ErrSourceExists) {
			code = codes.AlreadyExists
		}
		return nil, status.Errorf(code, "failed to create neighbour table: %v", err)
	}
	return &operatorpb.CreateNeighbourTableResponse{}, nil
}

func (m *NeighbourService) UpdateTable(
	ctx context.Context,
	req *operatorpb.UpdateNeighbourTableRequest,
) (*operatorpb.UpdateNeighbourTableResponse, error) {
	if err := m.neighTable.UpdateSource(req.GetName(), req.GetDefaultPriority()); err != nil {
		code := codes.Internal
		if errors.Is(err, neigh.ErrSourceNotFound) {
			code = codes.NotFound
		}
		return nil, status.Errorf(code, "failed to update neighbour table: %v", err)
	}
	return &operatorpb.UpdateNeighbourTableResponse{}, nil
}

func (m *NeighbourService) RemoveTable(
	ctx context.Context,
	req *operatorpb.RemoveNeighbourTableRequest,
) (*operatorpb.RemoveNeighbourTableResponse, error) {
	if err := m.neighTable.DeleteSource(req.GetName()); err != nil {
		code := codes.Internal
		switch {
		case errors.Is(err, neigh.ErrSourceNotFound):
			code = codes.NotFound
		case errors.Is(err, neigh.ErrBuiltInSource):
			code = codes.FailedPrecondition
		}
		return nil, status.Errorf(code, "failed to remove neighbour table: %v", err)
	}
	return &operatorpb.RemoveNeighbourTableResponse{}, nil
}

func (m *NeighbourService) ListTables(
	ctx context.Context,
	req *operatorpb.ListNeighbourTablesRequest,
) (*operatorpb.ListNeighbourTablesResponse, error) {
	sources := m.neighTable.ListSources()

	tables := make([]*operatorpb.NeighbourTableInfo, 0, len(sources))
	for _, src := range sources {
		tables = append(tables, &operatorpb.NeighbourTableInfo{
			Name:            src.Name,
			DefaultPriority: src.DefaultPriority,
			EntryCount:      int64(src.EntryCount),
			BuiltIn:         src.BuiltIn,
		})
	}

	return &operatorpb.ListNeighbourTablesResponse{
		Tables: tables,
	}, nil
}

func (m *NeighbourService) UpdateNeighbours(
	ctx context.Context,
	req *operatorpb.UpdateNeighboursRequest,
) (*operatorpb.UpdateNeighboursResponse, error) {
	table := req.GetTable()
	if table == "" {
		table = defaultStaticTable
	}

	entries := make([]neigh.NeighbourEntry, 0, len(req.GetEntries()))
	for _, e := range req.GetEntries() {
		addr, err := e.GetNextHop().ToAddr()
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid nexthop (bytes=%x): %v", e.GetNextHop().GetAddr(), err)
		}

		entries = append(entries, neigh.NeighbourEntry{
			NextHop: addr,
			Ifindex: int(e.GetIfindex()),
			HardwareRoute: neigh.HardwareRoute{
				SourceMAC:      e.GetHardwareAddr().EUI48(),
				DestinationMAC: e.GetLinkAddr().EUI48(),
				Device:         e.GetDevice(),
			},
			UpdatedAt: time.Now(),
			State:     neigh.NeighbourStatePermanent,
			Priority:  e.GetPriority(),
		})
	}

	if err := m.neighTable.Add(table, entries); err != nil {
		code := codes.Internal
		if errors.Is(err, neigh.ErrSourceNotFound) {
			code = codes.NotFound
		}
		return nil, status.Errorf(code, "failed to add neighbours: %v", err)
	}

	return &operatorpb.UpdateNeighboursResponse{}, nil
}

func (m *NeighbourService) RemoveNeighbours(
	ctx context.Context,
	req *operatorpb.RemoveNeighboursRequest,
) (*operatorpb.RemoveNeighboursResponse, error) {
	table := req.GetTable()
	if table == "" {
		table = defaultStaticTable
	}

	addrs := make([]netip.Addr, 0, len(req.GetNextHops()))
	for _, hop := range req.GetNextHops() {
		addr, err := hop.ToAddr()
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid next_hop (bytes=%x): %v", hop.GetAddr(), err)
		}
		addrs = append(addrs, addr)
	}

	var err error
	if req.GetDevice() == "" {
		err = m.neighTable.Remove(table, addrs)
	} else {
		keys := make([]neigh.Key, 0, len(addrs))
		for _, address := range addrs {
			key, keyErr := neigh.NewKey(address, req.GetDevice())
			if keyErr != nil {
				return nil, status.Error(codes.InvalidArgument, keyErr.Error())
			}
			keys = append(keys, key)
		}
		err = m.neighTable.RemoveScoped(table, keys)
	}
	if err != nil {
		code := codes.Internal
		if errors.Is(err, neigh.ErrSourceNotFound) {
			code = codes.NotFound
		}
		return nil, status.Errorf(code, "failed to remove neighbours: %v", err)
	}

	return &operatorpb.RemoveNeighboursResponse{}, nil
}

// SwapNeighbours validates a complete observation before replacing its table.
//
// The response acknowledges the table replacement; FIB application follows
// asynchronously when hardware routes or source bindings change.
func (m *NeighbourService) SwapNeighbours(
	ctx context.Context,
	req *operatorpb.SwapNeighboursRequest,
) (*operatorpb.SwapNeighboursResponse, error) {
	entries, err := req.ToNeighbourEntries()
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	links := make(map[int]string, len(req.GetLinks()))
	for index, device := range req.GetLinks() {
		links[int(index)] = device
	}
	if err := m.neighTable.SwapSourceContext(ctx, req.GetTable(), entries, links); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, status.FromContextError(err).Err()
		}
		return nil, status.Errorf(codes.NotFound, "failed to swap neighbours: %v", err)
	}
	if m.onSnapshot != nil {
		m.onSnapshot()
	}
	return &operatorpb.SwapNeighboursResponse{}, nil
}
