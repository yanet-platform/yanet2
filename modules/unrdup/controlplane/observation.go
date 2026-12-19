package unrdup

import (
	"bytes"
	"crypto/sha256"
	"slices"
	"sync/atomic"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	pb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrduppb/v1"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

func (m *backend) List() ([]string, error) {
	generation, err := m.pin(false)
	if err != nil {
		return nil, err
	}
	defer generation.Release()
	var names []string
	for _, entry := range generation.Modules() {
		if entry.Type == moduleType && generation.LookupModule(moduleType, entry.Name).Retired == 0 {
			names = append(names, entry.Name)
		}
	}
	slices.Sort(names)
	return names, nil
}

func accepted(record *layout.UnrdupModuleConfig) (*pb.Config, error) {
	invalid := status.Error(codes.DataLoss, "inconsistent unrdup export")
	if record == nil || record.CpModule.Retired > 1 || record.CpModule.Retired == 1 && record.ExportSize != 0 ||
		record.RetiredCount > maxRetired || record.RetiredIds.IsNil() != (record.RetiredCount == 0) ||
		record.Revision == [32]byte{} || record.ExportSize > exportLimit || record.AcceptedExport.IsNil() != (record.ExportSize == 0) {
		return nil, invalid
	}
	config := &pb.Config{}
	if err := proto.Unmarshal(unsafe.Slice(record.AcceptedExport.Get(), record.ExportSize), config); err != nil {
		return nil, invalid
	}
	converted, err := configFromProto(config)
	if err != nil {
		return nil, invalid
	}
	source4, _ := converted.SourceV4.IPv4()
	source6, _ := converted.SourceV6.IPv6()
	if !unrdupshm.MatchesProjection(record, source4, source6, converted.Services) {
		return nil, invalid
	}
	seen := map[[32]byte]bool{}
	for _, service := range converted.Services {
		seen[service.Incarnation] = true
	}
	for _, identity := range history(record) {
		if identity == [32]byte{} || seen[identity] {
			return nil, invalid
		}
		seen[identity] = true
	}
	return config, nil
}

func adopted(generation *layout.CpConfigGen) bool {
	config := generation.DpConfig.Get()
	if config == nil || config.WorkerCount == 0 || generation.ConfigGenEctxCount != config.WorkerCount || config.Workers.Get() == nil || generation.ConfigGenEctxs.Get() == nil {
		return false
	}
	workers := unsafe.Slice(config.Workers.Get(), config.WorkerCount)
	roots := unsafe.Slice(generation.ConfigGenEctxs.Get(), config.WorkerCount)
	for idx := range workers {
		worker, root := workers[idx].Get(), roots[idx].Get()
		if worker == nil || root == nil || root.CpConfigGen.Get() != generation || atomic.LoadUint64(&worker.Idx) != uint64(idx) || worker.ConfigGenEctx.Load() != root || !config.ExternalWorkerRounds && atomic.LoadUint64(&worker.Gen) != generation.Gen {
			return false
		}
	}
	return true
}

func observeBudget(bucket *layout.UnrdupService, config *pb.Config, service *pb.Service, active, clock bool) *pb.Budget {
	result := &pb.Budget{Incarnation: bytes.Clone(bucket.Incarnation[:])}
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
	for _, local := range service.Locals.Members {
		locals[string(local.Addr)] = true
	}
	for _, peer := range service.Peers.Members {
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

func (m *backend) Show(name string) (*pb.ShowConfigResponse, error) {
	generation, err := m.pin(false)
	if err != nil {
		return nil, err
	}
	defer generation.Release()
	record := (*layout.UnrdupModuleConfig)(unsafe.Pointer(generation.LookupModule(moduleType, name)))
	if record == nil || record.CpModule.Retired == 1 {
		return nil, status.Error(codes.NotFound, "missing configuration")
	}
	config, err := accepted(record)
	if err != nil {
		return nil, err
	}
	response := &pb.ShowConfigResponse{Name: name, Config: config, Revision: bytes.Clone(record.Revision[:])}
	positions, known := cpconfig.ModulePositions(generation, moduleType, name)
	if !known {
		return response, nil
	}
	observation := &pb.Observation{Generation: generation.Gen.Gen, Adopted: len(positions) > 0 && adopted(generation.Gen)}
	devices := map[string]bool{}
	for _, position := range positions {
		devices[position.Device] = true
		counters, err := generation.ModuleCounters(position, nil)
		if err != nil {
			return response, nil
		}
		for _, counter := range counters {
			for worker, values := range counter.Values {
				observation.Counters = append(observation.Counters, &pb.Counter{Device: position.Device, Pipeline: position.Pipeline, Function: position.Function, Chain: position.Chain, Worker: uint64(worker), Name: counter.Name, Values: values})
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
