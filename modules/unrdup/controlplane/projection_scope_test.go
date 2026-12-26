//go:build linux && (amd64 || arm64)

package unrdup_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
)

// Test_Unrdup_ProjectionScope treats all names in this instance as one deployment.
// Changing the name alone must not mint another budget.
func Test_Unrdup_ProjectionScope(t *testing.T) {
	for _, tc := range []struct {
		name   string
		retire bool
		remove bool
	}{
		{name: "active"},
		{name: "retired by replacement", retire: true},
		{name: "retired by deletion", remove: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"unrdup"}, ObjectTypes: []string{"l3b_ownership"}, CPMemory: 64 << 20})
			instance := dataplane.Instance()
			owner, err := agent.Attach(instance, "unrdup", 16<<20)
			require.NoError(t, err)
			backend := unrdup.NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver))
			service := unrdup.NewUnrdupService(backend)
			policy := budgetConfig(1)
			created, err := updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{Name: "alpha", Config: policy})
			require.NoError(t, err)

			pin, err := instance.Pin()
			require.NoError(t, err)
			defer pin.Release()
			old := (*layout.UnrdupModuleConfig)(unsafe.Pointer(pin.LookupModule("unrdup", "alpha"))).Services.Get()
			old.Credit = 71
			last := old.LastMs
			if tc.retire {
				_, err = updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{
					Name: "alpha", Config: budgetConfig(2), ExpectedRevision: created.Revision,
				})
				require.NoError(t, err)
			} else if tc.remove {
				_, err = deleteConfig(service, t.Context(), &pb.DeleteConfigRequestT{
					Name: "alpha", ExpectedRevision: created.Revision,
				})
				require.NoError(t, err)
			}
			current := unrdup.NewUnrdupService(backend)
			before := instance.Cp.CpConfigGen.Load()
			free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
			request := &pb.UpdateConfigRequestT{Name: "beta", Config: budgetConfig(1)}
			require.NoError(t, fbtest.Receive(pb.NewUpdateConfigRequest(request.Name, request.Config, request.ExpectedRevision)).Validate())
			response, err := updateConfig(current, t.Context(), request)
			if tc.retire || tc.remove {
				require.NoError(t, err)
				shown, err := showConfig(current, t.Context(), &pb.ShowConfigRequestT{Name: "beta"})
				require.NoError(t, err)
				budget := shown.Observed.Budgets[0]
				require.True(t, budget.Available)
				require.Equal(t, min(uint64(4000), 71+3*(*budget.LastMs-last)), *budget.CreditMilli)
				require.Equal(t, last, old.LastMs)
				require.EqualValues(t, 71, old.Credit)
				return
			}
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			require.Nil(t, response)
			require.Same(t, before, instance.Cp.CpConfigGen.Load())
			require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
			_, err = showConfig(current, t.Context(), &pb.ShowConfigRequestT{Name: "beta"})
			require.Equal(t, codes.NotFound, status.Code(err))
			request.Config = budgetConfig(2)
			accepted, err := updateConfig(current, t.Context(), request)
			require.NoError(t, err)
			request.ExpectedRevision = accepted.Revision
			request.Config = policy
			before = instance.Cp.CpConfigGen.Load()
			free = shmalloc.FreeSize(&owner.Agent.BlockAllocator)
			_, err = updateConfig(current, t.Context(), request)
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			require.Same(t, before, instance.Cp.CpConfigGen.Load())
			require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
		})
	}
}

// Test_Unrdup_RevisionRequired verifies that a stale revision cannot
// change a live configuration or overwrite its retirement history.
func Test_Unrdup_RevisionRequired(t *testing.T) {
	for _, tc := range []struct {
		name     string
		archived bool
		remove   bool
		want     codes.Code
	}{
		{name: "replace", want: codes.Aborted},
		{name: "delete", remove: true, want: codes.Aborted},
		{name: "replace archive", archived: true, want: codes.Aborted},
		{name: "delete archive", archived: true, remove: true, want: codes.NotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"unrdup"}, ObjectTypes: []string{"l3b_ownership"}})
			owner, err := agent.Attach(dataplane.Instance(), "unrdup", 8<<20)
			require.NoError(t, err)
			backend := unrdup.NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver))
			service := unrdup.NewUnrdupService(backend)
			policy := budgetConfig(1)
			created, err := updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{Name: "alpha", Config: policy})
			require.NoError(t, err)
			stale := created.Revision

			if tc.archived {
				_, err = deleteConfig(service, t.Context(), &pb.DeleteConfigRequestT{
					Name: "alpha", ExpectedRevision: stale,
				})
				require.NoError(t, err)
			} else {
				policy.Services[0].FanoutBurst++
				created, err = updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{
					Name: "alpha", ExpectedRevision: stale, Config: policy,
				})
				require.NoError(t, err)
				require.NotEqual(t, stale, created.Revision)
			}
			free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
			before := owner.Instance.Cp.CpConfigGen.Load()
			if tc.remove {
				_, err = deleteConfig(service, t.Context(), &pb.DeleteConfigRequestT{
					Name: "alpha", ExpectedRevision: stale,
				})
			} else {
				_, err = updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{
					Name: "alpha", ExpectedRevision: stale, Config: &pb.ConfigT{},
				})
			}
			require.Equal(t, tc.want, status.Code(err))
			require.Same(t, before, owner.Instance.Cp.CpConfigGen.Load())
			require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
			read, err := showConfig(service, t.Context(), &pb.ShowConfigRequestT{Name: "alpha"})
			if tc.archived {
				require.Equal(t, codes.NotFound, status.Code(err))
				_, err = updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{Name: "alpha", Config: policy})
				require.NoError(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, created.Revision, read.Revision)
			require.Equal(t, policy, read.Config)
		})
	}
}

// Test_Unrdup_ProjectionLifetime verifies that two readers keep a replaced
// record alive until both release it, including across owner takeover.
func Test_Unrdup_ProjectionLifetime(t *testing.T) {
	for _, takeover := range []bool{false, true} {
		name := "same owner"
		if takeover {
			name = "new owner"
		}
		t.Run(name, func(t *testing.T) {
			dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"unrdup"}, ObjectTypes: []string{"l3b_ownership"}, CPMemory: 64 << 20})
			instance := dataplane.Instance()
			owner, err := agent.Attach(instance, "unrdup", 16<<20)
			require.NoError(t, err)
			delivery := cpconfig.WithDelivery(dataplane.Deliver)
			refused := status.Error(codes.Unavailable, "installation refused")
			var failure error
			check := cpconfig.WithInstallCheck(func() error { return failure })
			service := unrdup.NewUnrdupService(unrdup.NewBackend(owner, delivery, check))
			policy := budgetConfig(1)
			created, err := updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{Name: "alpha", Config: policy})
			require.NoError(t, err)
			oneRecord := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
			first, err := instance.Pin()
			require.NoError(t, err)
			defer first.Release()
			last, err := instance.Pin()
			require.NoError(t, err)
			defer last.Release()
			require.Same(t, first.Gen, last.Gen)
			old := (*layout.UnrdupModuleConfig)(unsafe.Pointer(last.LookupModule("unrdup", "alpha")))
			require.NotNil(t, old)
			superseded := func() int {
				t.Helper()
				for _, entry := range instance.Agents() {
					if entry.Name == "unrdup" {
						return entry.Superseded
					}
				}
				t.Fatal("missing publisher")
				return 0
			}
			if takeover {
				owner, err = agent.Attach(instance, "unrdup", 16<<20)
				require.NoError(t, err)
				service = unrdup.NewUnrdupService(unrdup.NewBackend(owner, delivery, check))
			}
			updated := budgetConfig(1)
			updated.Services[0].FanoutRate++
			replace := &pb.UpdateConfigRequestT{Name: "alpha", Config: updated, ExpectedRevision: created.Revision}
			bucket := old.Services.Get()
			require.NotNil(t, bucket)
			bucket.Credit = 113
			lastDebit := bucket.LastMs
			free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
			zoneFree := shmalloc.FreeSize(&instance.Cp.BlockAllocator)
			failure = refused
			_, err = updateConfig(service, t.Context(), replace)
			require.ErrorIs(t, err, refused)
			require.Same(t, last.Gen, instance.Cp.CpConfigGen.Load())
			require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
			require.Equal(t, zoneFree, shmalloc.FreeSize(&instance.Cp.BlockAllocator))
			require.EqualValues(t, 1, bucket.Active)
			require.Zero(t, bucket.Locked)
			require.EqualValues(t, 113, bucket.Credit)
			require.Equal(t, lastDebit, bucket.LastMs)
			failure = nil
			accepted, err := updateConfig(service, t.Context(), replace)
			require.NoError(t, err)
			current := instance.Cp.CpConfigGen.Load()
			stale := func() {
				t.Helper()
				_, err := updateConfig(service, t.Context(), replace)
				require.Equal(t, codes.Aborted, status.Code(err))
				require.Same(t, current, instance.Cp.CpConfigGen.Load())
			}
			first.Release()
			stale()
			require.Same(t, &old.CpModule, last.LookupModule("unrdup", "alpha"))
			require.Equal(t, created.Revision, old.Revision[:])
			require.Zero(t, old.Services.Get().Active)
			if takeover {
				require.Equal(t, 1, superseded())
			} else {
				require.Less(t, shmalloc.FreeSize(&owner.Agent.BlockAllocator), oneRecord)
			}
			last.Release()
			require.Zero(t, superseded())
			// A refused write also gives the current publisher a cleanup pass.
			for range 2 {
				stale()
				require.Equal(t, oneRecord, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
			}
			read, err := showConfig(service, t.Context(), &pb.ShowConfigRequestT{Name: "alpha"})
			require.NoError(t, err)
			require.Equal(t, accepted.Revision, read.Revision)
			require.Equal(t, updated, read.Config)
		})
	}
}
