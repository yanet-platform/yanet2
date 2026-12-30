package fwstatefb

import (
	"cmp"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

// Target selects the pipeline module managed by the service.
type Target uint8

const (
	Local Target = iota
	Receiver
)

func NewListConfigsRequest() *xgrpc.FlatBuffer[ListConfigsRequest] {
	return Local.NewListConfigsRequest()
}

func (m Target) NewListConfigsRequest() *xgrpc.FlatBuffer[ListConfigsRequest] {
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&ListConfigsRequestT{Receive: m == Receiver}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ListConfigsRequest](builder)
}

func NewShowConfigRequest(name string, okIfNotFound bool) *xgrpc.FlatBuffer[ShowConfigRequest] {
	return Local.NewShowConfigRequest(name, okIfNotFound)
}

func (m Target) NewShowConfigRequest(name string, okIfNotFound bool) *xgrpc.FlatBuffer[ShowConfigRequest] {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&ShowConfigRequestT{Receive: m == Receiver, Name: name, OkIfNotFound: okIfNotFound}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ShowConfigRequest](builder)
}

func NewDeleteConfigRequest(name string) *xgrpc.FlatBuffer[DeleteConfigRequest] {
	return Local.NewDeleteConfigRequest(name)
}

func (m Target) NewDeleteConfigRequest(name string) *xgrpc.FlatBuffer[DeleteConfigRequest] {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&DeleteConfigRequestT{Receive: m == Receiver, Name: name}).Pack(builder))
	return xgrpc.TakeFlatBuffer[DeleteConfigRequest](builder)
}

// Allow space for both tables, vtables and padding. Each IPv6 address
// uses 16 bytes, with another eight per struct for the port and padding.
func configBuilder(stringBytes, endpoints, listeners int) *flatbuffers.Builder {
	const endpointSize, listenerSize = 40, 24
	return flatbuffers.NewBuilder(192 + stringBytes + endpointSize*endpoints + listenerSize*listeners)
}

// NewUpdateConfigRequest preserves explicit unlinks. The generated object
// API omits empty strings, which would leave the corresponding link intact.
func NewUpdateConfigRequest(
	name string, mapNameV4, mapNameV6 *string, settings *SyncConfigT,
) *xgrpc.FlatBuffer[UpdateConfigRequest] {
	return Local.NewUpdateConfigRequest(name, mapNameV4, mapNameV6, settings)
}

func (m Target) NewUpdateConfigRequest(
	name string, mapNameV4, mapNameV6 *string, settings *SyncConfigT,
) *xgrpc.FlatBuffer[UpdateConfigRequest] {
	stringBytes := len(name)
	if mapNameV4 != nil {
		stringBytes += len(*mapNameV4)
	}
	if mapNameV6 != nil {
		stringBytes += len(*mapNameV6)
	}
	var endpoints, listeners int
	if settings != nil {
		endpoints, listeners = len(settings.Endpoints), len(settings.Listeners)
	}
	builder := configBuilder(stringBytes, endpoints, listeners)
	nameOffset := builder.CreateString(name)
	var mapV4, mapV6 flatbuffers.UOffsetT
	if mapNameV4 != nil {
		mapV4 = builder.CreateString(*mapNameV4)
	}
	if mapNameV6 != nil {
		mapV6 = builder.CreateString(*mapNameV6)
	}
	syncOffset := settings.Pack(builder)
	UpdateConfigRequestStart(builder)
	UpdateConfigRequestAddReceive(builder, m == Receiver)
	UpdateConfigRequestAddName(builder, nameOffset)
	UpdateConfigRequestAddMapNameV4(builder, mapV4)
	UpdateConfigRequestAddMapNameV6(builder, mapV6)
	UpdateConfigRequestAddSyncConfig(builder, syncOffset)
	builder.Finish(UpdateConfigRequestEnd(builder))
	return xgrpc.TakeFlatBuffer[UpdateConfigRequest](builder)
}

// All published snapshots carry every scalar. The first update falls
// back to the same complete representation as subsequent updates.
var initialSettings = func() *SyncConfig {
	builder := flatbuffers.NewBuilder(128)
	builder.Finish(DefaultSyncConfig().Pack(builder))
	return GetRootAsSyncConfig(builder.FinishedBytes(), 0)
}()

// Merge builds an independent read snapshot. Both links are written even
// when empty so replay can unlink maps on a previously configured target.
func (m *UpdateConfigRequest) Merge(previous *ShowConfigResponse) *ShowConfigResponse {
	mapV4, mapV6 := m.MapNameV4(), m.MapNameV6()
	stored := initialSettings
	if previous != nil {
		if mapV4 == nil {
			mapV4 = previous.MapNameV4()
		}
		if mapV6 == nil {
			mapV6 = previous.MapNameV6()
		}
		stored = previous.SyncConfig(nil)
	}
	update := m.SyncConfig(nil)
	if update == nil {
		update = stored
	}

	builder := configBuilder(len(m.Name())+len(mapV4)+len(mapV6), update.EndpointsLength(), update.ListenersLength())
	nameOffset := builder.CreateByteString(m.Name())
	mapV4Offset := builder.CreateByteString(mapV4)
	mapV6Offset := builder.CreateByteString(mapV6)
	syncOffset := mergeSettings(builder, update, stored)
	ShowConfigResponseStart(builder)
	ShowConfigResponseAddReceive(builder, m.Receive())
	ShowConfigResponseAddName(builder, nameOffset)
	ShowConfigResponseAddMapNameV4(builder, mapV4Offset)
	ShowConfigResponseAddMapNameV6(builder, mapV6Offset)
	ShowConfigResponseAddSyncConfig(builder, syncOffset)
	builder.Finish(ShowConfigResponseEnd(builder))
	return GetRootAsShowConfigResponse(builder.FinishedBytes(), 0)
}

// Only an omitted sync table keeps the old lists. A present table supplies
// all replacements, including when it contains only a scalar.
func mergeSettings(builder *flatbuffers.Builder, update, stored *SyncConfig) flatbuffers.UOffsetT {
	var endpoint SyncEndpoint
	var source, destination commonfb.IPv6Address
	endpointCount := update.EndpointsLength()
	SyncConfigStartEndpointsVector(builder, endpointCount)
	for idx := range endpointCount {
		update.Endpoints(&endpoint, endpointCount-1-idx)
		endpoint.SrcAddr(&source)
		endpoint.DstAddr(&destination)
		CreateSyncEndpoint(builder, source.Hi(), source.Lo(), destination.Hi(), destination.Lo(), endpoint.Port())
	}
	endpoints := builder.EndVector(endpointCount)

	var listener SyncListenEndpoint
	listenerCount := update.ListenersLength()
	SyncConfigStartListenersVector(builder, listenerCount)
	for idx := range listenerCount {
		update.Listeners(&listener, listenerCount-1-idx)
		listener.DstAddr(&destination)
		CreateSyncListenEndpoint(builder, destination.Hi(), destination.Lo(), listener.Port())
	}
	listeners := builder.EndVector(listenerCount)

	var targets flatbuffers.UOffsetT
	if count := update.EndpointTargetsLength(); count != 0 {
		offsets := make([]flatbuffers.UOffsetT, count)
		var target SyncTarget
		for idx := range offsets {
			update.EndpointTargets(&target, idx)
			offsets[idx] = target.UnPack().Pack(builder)
		}
		SyncConfigStartEndpointTargetsVector(builder, count)
		for idx := count - 1; idx >= 0; idx-- {
			builder.PrependUOffsetT(offsets[idx])
		}
		targets = builder.EndVector(count)
	}
	SyncConfigStart(builder)
	SyncConfigAddEndpointTargets(builder, targets)
	SyncConfigAddEndpoints(builder, endpoints)
	SyncConfigAddListeners(builder, listeners)
	SyncConfigAddTcpSynAck(builder, *cmp.Or(update.TcpSynAck(), stored.TcpSynAck()))
	SyncConfigAddTcpSyn(builder, *cmp.Or(update.TcpSyn(), stored.TcpSyn()))
	SyncConfigAddTcpFin(builder, *cmp.Or(update.TcpFin(), stored.TcpFin()))
	SyncConfigAddTcp(builder, *cmp.Or(update.Tcp(), stored.Tcp()))
	SyncConfigAddUdp(builder, *cmp.Or(update.Udp(), stored.Udp()))
	SyncConfigAddDefault(builder, *cmp.Or(update.Default(), stored.Default()))
	SyncConfigAddSyncSuppressTimeout(builder, *cmp.Or(update.SyncSuppressTimeout(), stored.SyncSuppressTimeout()))
	SyncConfigAddSyncMtu(builder, *cmp.Or(update.SyncMtu(), stored.SyncMtu()))
	return SyncConfigEnd(builder)
}
