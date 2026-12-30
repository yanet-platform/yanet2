package unrdup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"slices"
	"sync/atomic"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

func (m *backend) List(ctx context.Context) ([]string, error) {
	generation, err := m.pin(ctx, false)
	if err != nil {
		return nil, err
	}
	defer generation.ReleaseContext(ctx)
	var names []string
	for _, entry := range generation.Modules() {
		if entry.Type == moduleType {
			names = append(names, entry.Name)
		}
	}
	slices.Sort(names)
	return names, nil
}

func accepted(record *layout.UnrdupModuleConfig) (*pb.ConfigT, error) {
	invalid := status.Error(codes.DataLoss, "inconsistent unrdup export")
	if record == nil || record.Revision == [32]byte{} || record.ExportSize > exportLimit || record.AcceptedExport.IsNil() != (record.ExportSize == 0) {
		return nil, invalid
	}
	var request pb.UpdateConfigRequest
	if !request.InitFlatBuffer(bytes.Clone(unsafe.Slice(record.AcceptedExport.Get(), record.ExportSize))) {
		return nil, invalid
	}
	config := request.Config(nil)
	converted, err := pb.ReadConfig(config)
	if err != nil || unrdupshm.ValidateProjection(converted.Services) != nil || !unrdupshm.MatchesProjection(record, converted.SourceV4, converted.SourceV6, converted.Services) {
		return nil, invalid
	}
	return config.UnPack(), nil
}

func observeBudget(bucket *layout.UnrdupService, config *pb.ConfigT, service *pb.ServiceT, active, clock bool) *pb.BudgetT {
	result := &pb.BudgetT{Vip: service.Vip}
	if !clock || !atomic.CompareAndSwapUint32(&bucket.Locked, 0, 1) {
		return result
	}
	now, err := l3bshm.MonotonicMillis()
	credit, last := bucket.Credit, bucket.LastMs
	result.Available = err == nil && last <= now && bucket.Active == 1 && credit <= uint64(bucket.FanoutBurst)*1000
	atomic.StoreUint32(&bucket.Locked, 0)
	if !result.Available {
		return result
	}
	result.CreditMilli, result.LastMs = &credit, &last
	locals := map[string]bool{}
	for _, local := range service.Locals {
		locals[string(local.Addr)] = true
	}
	for _, peer := range service.Peers {
		if locals[string(peer.Addr)] {
			continue
		}
		if len(peer.Addr) == 4 && config.SourceV4 == nil || len(peer.Addr) == 16 && config.SourceV6 == nil {
			return result
		}
	}
	result.FanoutReady = active && bucket.PeerCount <= uint64(bucket.FanoutBurst)
	return result
}

func (m *backend) Show(ctx context.Context, name string, configOnly bool) (*pb.ShowConfigResponseT, error) {
	generation, err := m.pin(ctx, false)
	if err != nil {
		return nil, err
	}
	defer generation.ReleaseContext(ctx)
	record := (*layout.UnrdupModuleConfig)(unsafe.Pointer(generation.LookupModule(moduleType, name)))
	if record == nil {
		return nil, status.Error(codes.NotFound, "missing configuration")
	}
	config, err := accepted(record)
	if err != nil {
		return nil, err
	}
	response := &pb.ShowConfigResponseT{Name: name, Config: config, Revision: bytes.Clone(record.Revision[:])}
	if configOnly {
		return response, nil
	}
	positions := generation.NamedModulePositions(moduleType, name)
	observation := &pb.ObservationT{Generation: generation.Gen.Gen, Adopted: len(positions) > 0 && zone.WorkerAdoption(generation.Gen.DpConfig.Get(), generation.Gen, nil) == zone.WorkersAdopted}
	devices := map[string]bool{}
	for _, position := range positions {
		devices[position.Device] = true
		counters, err := generation.ModuleCounters(position, nil)
		if err != nil {
			return response, nil
		}
		for _, counter := range counters {
			for worker, values := range counter.Values {
				observation.Counters = append(observation.Counters, &pb.CounterT{Device: position.Device, Pipeline: position.Pipeline, Function: position.Function, Chain: position.Chain, Worker: uint64(worker), Name: counter.Name, Values: values})
			}
		}
	}
	domain, err := l3bshm.ClockDomain()
	clock := err == nil && sha256.Sum256([]byte(domain)) == record.ClockDomain
	for idx, service := range config.Services {
		observation.Budgets = append(observation.Budgets, observeBudget(&buckets(record)[idx], config, service, observation.Adopted && devices[service.Ingress], clock))
	}
	if m.agent.Instance.Cp.CpConfigGen.Load() == generation.Gen {
		response.Observed = observation
	}
	return response, nil
}
