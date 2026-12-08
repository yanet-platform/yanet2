package l3b_test

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// workerManifestBytes encodes a manifest with the given composition in the
// canonical layout.
func workerManifestBytes(t *testing.T, workers int) []byte {
	t.Helper()
	total := authority.WorkerManifestPrefixBytes + workers*12 + workers*12 +
		authority.WorkerManifestTrailerBytes
	var buffer bytes.Buffer
	buffer.WriteString(authority.WorkerAssignmentTag)
	put32 := func(value uint32) {
		var word [4]byte
		binary.BigEndian.PutUint32(word[:], value)
		buffer.Write(word[:])
	}
	put16 := func(value uint16) {
		var half [2]byte
		binary.BigEndian.PutUint16(half[:], value)
		buffer.Write(half[:])
	}
	put32(uint32(total))
	put32(uint32(workers))
	put32(uint32(workers))
	put32(0)
	for worker := range workers {
		put32(uint32(worker))
		put16(uint16(worker + 1))
		put16(0)
		put32(1)
		put32(0)
		put32(uint32(worker))
		buffer.WriteByte(1)
		buffer.Write([]byte{0, 0, 0})
	}
	sealedManifest, err := authority.SealWorkerAssignmentManifest(buffer.Bytes())
	require.NoError(t, err)

	return sealedManifest.Bytes
}

// workerManifestFixture seals a manifest and returns a read-only descriptor of
// it, which is the form the supervisor hands over.
func workerManifestFixture(t *testing.T, workers int) *os.File {
	t.Helper()
	fd, err := unix.MemfdCreate("worker-manifest",
		unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	require.NoError(t, err)
	writer := os.NewFile(uintptr(fd), "worker-manifest")
	_, err = writer.Write(workerManifestBytes(t, workers))
	require.NoError(t, err)
	_, err = writer.Seek(0, io.SeekStart)
	require.NoError(t, err)
	_, err = unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS,
		unix.F_SEAL_SEAL|unix.F_SEAL_SHRINK|unix.F_SEAL_GROW|unix.F_SEAL_WRITE)
	require.NoError(t, err)
	reader, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", fd))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	t.Cleanup(func() { _ = reader.Close() })

	return reader
}

// publisherV2LaunchHandoff is one launch, its exact profile and the assignment
// that names that profile.
func publisherV2LaunchHandoff(t *testing.T) (
	authority.PublisherV2Launch, *l3b.Config, *authority.InstanceProfile,
) {
	t.Helper()
	launch := authority.PublisherV2Launch{
		Epoch:        1,
		Instance:     42,
		Participants: 2,
		Guards:       10,
		Workers:      1,
		Receipts: authority.Block11Capacity{
			MutationSlots:   4,
			EpochRecoveries: 2,
		},
		Writer: authority.Block12Capacity{
			Permits:           16,
			MutationSlots:     4,
			TargetHeads:       8,
			HealthAssignments: 3,
			HealthStreams:     1,
			HealthCheckers:    6,
			HealthOutcomes:    4,
			HealthObligations: 2,
		},
	}
	profile, err := launch.Profile()
	require.NoError(t, err)
	instance, digest, err := profile.PublisherV2ProfileIdentity()
	require.NoError(t, err)
	cfg := &l3b.Config{
		PublisherV2: &l3b.PublisherV2Assignment{
			ExpectedInstance:         instance,
			ExpectedWorkers:          1,
			PermitCapacity:           uint32(launch.Writer.Permits),
			MutationSlots:            uint32(launch.Writer.MutationSlots),
			ModuleTargetHeads:        uint32(launch.Writer.TargetHeads),
			HealthAssignments:        uint32(launch.Writer.HealthAssignments),
			HealthStreams:            uint32(launch.Writer.HealthStreams),
			HealthCheckers:           uint32(launch.Writer.HealthCheckers),
			HealthOutcomes:           uint32(launch.Writer.HealthOutcomes),
			HealthDisableObligations: uint32(launch.Writer.HealthObligations),
			ProfileDigest:            hex.EncodeToString(digest[:]),
		},
	}

	return launch, cfg, profile
}

// Test_BootstrapPublisherV2Authority_AbsentIsNotALaunch verifies that a v1
// process keeps its path: no launch variable means no attachment.
func Test_BootstrapPublisherV2Authority_AbsentIsNotALaunch(t *testing.T) {
	_, cfg, _ := publisherV2LaunchHandoff(t)
	// Absent, not empty: an empty value is a broken transfer and is refused, so
	// the variable has to be removed for this test to be about absence.
	t.Setenv(authority.PublisherV2LaunchEnv, "")
	require.NoError(t, os.Unsetenv(authority.PublisherV2LaunchEnv))

	live, err := l3b.BootstrapPublisherV2Authority(cfg)
	require.NoError(t, err)
	require.Nil(t, live)
}

// Test_BootstrapPublisherV2Authority_RefusesTheEnvelope verifies that a launch
// envelope this build cannot describe is an error, not a fallback. These refusals
// happen before any descriptor is read, so they run in this process.
func Test_BootstrapPublisherV2Authority_RefusesTheEnvelope(t *testing.T) {
	_, cfg, _ := publisherV2LaunchHandoff(t)

	// A malformed envelope is an error, not a fallback.
	t.Setenv(authority.PublisherV2LaunchEnv, "{")
	live, err := l3b.BootstrapPublisherV2Authority(cfg)
	require.Nil(t, live)
	require.ErrorContains(t, err, "publisher_v2 launch")

	// An empty value is a broken transfer, not an absent one.
	t.Setenv(authority.PublisherV2LaunchEnv, "")
	live, err = l3b.BootstrapPublisherV2Authority(cfg)
	require.Nil(t, live)
	require.ErrorContains(t, err, "publisher_v2 launch is empty")

	// A launch missing the configured assignment is refused, but only after the
	// sealed manifest is proved; that case runs in the child below.
}

// Test_BootstrapPublisherV2Authority_ManifestHandoff runs the bootstrap in a child
// process with one chosen descriptor on fd 4, the way the supervisor hands it
// over. A fixed descriptor number belongs to the child: this test process never
// dups over descriptor 4 and never closes a descriptor it does not own.
func Test_BootstrapPublisherV2Authority_ManifestHandoff(t *testing.T) {
	if os.Getenv("L3B_MANIFEST_TEST_CHILD") == "1" {
		mode := os.Getenv("L3B_MANIFEST_TEST_MODE")
		launch, cfg, _ := publisherV2LaunchHandoff(t)
		encoded, err := authority.EncodePublisherV2Launch(launch)
		require.NoError(t, err)
		t.Setenv(authority.PublisherV2LaunchEnv, encoded)

		switch mode {
		case "no-config":
			cfg = nil
		case "empty-config":
			cfg = &l3b.Config{}
		case "mismatched-digest":
			// A launch that names another profile is refused by digest.
			other := launch
			other.Writer.Permits = 15
			otherProfile, err := other.Profile()
			require.NoError(t, err)
			_, otherDigest, err := otherProfile.PublisherV2ProfileIdentity()
			require.NoError(t, err)
			assignment := *cfg.PublisherV2
			assignment.ProfileDigest = hex.EncodeToString(otherDigest[:])
			mismatched := *cfg
			mismatched.PublisherV2 = &assignment
			cfg = &mismatched
		}

		live, err := l3b.BootstrapPublisherV2Authority(cfg)
		require.Nil(t, live)
		require.Error(t, err)
		_, writeError := io.WriteString(os.Stdout, err.Error()+"\n")
		require.NoError(t, writeError)
		return
	}

	// The child's first inherited descriptor is a placeholder for 3, so the
	// manifest lands on 4 exactly as it does in the supervisor.
	run := func(t *testing.T, mode string, manifest *os.File) string {
		t.Helper()
		command := exec.Command(os.Args[0],
			"-test.run=^Test_BootstrapPublisherV2Authority_ManifestHandoff$")
		command.Env = append(os.Environ(),
			"L3B_MANIFEST_TEST_CHILD=1", "L3B_MANIFEST_TEST_MODE="+mode)
		command.ExtraFiles = []*os.File{os.Stdin}
		if manifest != nil {
			command.ExtraFiles = append(command.ExtraFiles, manifest)
		}
		output, err := command.Output()
		require.NoError(t, err, string(output))

		return string(output)
	}

	launch, _, _ := publisherV2LaunchHandoff(t)
	workers := int(launch.Workers)

	// A missing descriptor, and a configuration that is missing or empty, are all
	// refused after the manifest is proved.
	require.Contains(t, run(t, "no-descriptor", nil), "manifest")
	require.Contains(t, run(t, "no-config", workerManifestFixture(t, workers)),
		"requires the configured assignment")
	require.Contains(t, run(t, "empty-config", workerManifestFixture(t, workers)),
		"requires the configured assignment")

	// Valid bytes in a read-only descriptor without the required seals are not a
	// sealed manifest. The fixture is a memfd that was never sealed, so the refusal
	// comes from the seal set itself and does not depend on what the temporary
	// filesystem supports.
	unsealedFD, err := unix.MemfdCreate("unsealed-manifest",
		unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	require.NoError(t, err)
	unsealed := os.NewFile(uintptr(unsealedFD), "unsealed-manifest")
	t.Cleanup(func() { _ = unsealed.Close() })
	_, err = unsealed.Write(workerManifestBytes(t, workers))
	require.NoError(t, err)
	_, err = unsealed.Seek(0, io.SeekStart)
	require.NoError(t, err)
	unsealedRead, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", unsealedFD))
	require.NoError(t, err)
	t.Cleanup(func() { _ = unsealedRead.Close() })
	require.Contains(t, run(t, "unsealed", unsealedRead), "not sealed")

	// The same valid bytes on a writable sealed descriptor are not the protected
	// input either: the access mode is proved separately from the seals.
	fd, err := unix.MemfdCreate("writable-manifest",
		unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	require.NoError(t, err)
	writable := os.NewFile(uintptr(fd), "writable-manifest")
	t.Cleanup(func() { _ = writable.Close() })
	_, err = writable.Write(workerManifestBytes(t, workers))
	require.NoError(t, err)
	_, err = writable.Seek(0, io.SeekStart)
	require.NoError(t, err)
	_, err = unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS,
		unix.F_SEAL_SEAL|unix.F_SEAL_SHRINK|unix.F_SEAL_GROW|unix.F_SEAL_WRITE)
	require.NoError(t, err)
	require.Contains(t, run(t, "writable", writable), "not read-only")

	// A sealed manifest that names another composition does not become this
	// launch's composition.
	require.Contains(t,
		run(t, "other-composition", workerManifestFixture(t, workers+2)),
		"sealed manifest declares",
	)
	require.Contains(t, run(t, "mismatched-digest", workerManifestFixture(t, workers)),
		"profile_digest")
}

// Test_BootstrapPublisherV2Authority_BindsBlock12 verifies the real path: a fresh
// backing, an enrolled control plane and block 12 bound to its own assignment.
func Test_BootstrapPublisherV2Authority_BindsBlock12(t *testing.T) {
	runPublisherV2Authority(t, func(live *l3b.PublisherV2Authority) {
		// The bound domain, not a local flag, admits writes.
		require.True(t, live.Admitted())
	})
}

// Test_PublisherV2Authority_AcceptsOneLinkedModuleConfig verifies the bounded
// one-link ModuleConfig acceptance on the real bootstrap.
//
// The controlled roster is an EXPLICIT test precondition: the dataplane child
// claims the block-7 roster and testutils.MarkPublisherV2Ready writes the
// worker rows with the synthetic journal value worker+1, which is not a
// physical journal. Within that precondition the producers are the real
// CreateService, CreateVirtualService and CreateModuleConfig calls.
//
// The direct create preflight negatives run before the positive: a wrong
// link, unknown outer request fields and a same-name grant of another kind
// must leave the complete backing untouched, and a valid grant still
// succeeds afterwards. The readback re-attaches the
// same backing through the test-only FD5 duplicate after the writer stopped
// normally, re-enters slot zero of the still-open epoch with the same assigned
// incarnation, and proves the accepted record from the separate attachment
// before the owner closes the epoch.
func Test_PublisherV2Authority_AcceptsOneLinkedModuleConfig(t *testing.T) {
	runPublisherV2Authority(t, func(live *l3b.PublisherV2Authority) {
		// FD5 is the test-only backing duplicate the launch handed over after
		// the FD4 manifest; it is the same shared file the live writer maps.
		backing := os.NewFile(5, "l3b-publisher-v2-backing-duplicate")
		image := func() []byte {
			info, err := backing.Stat()
			require.NoError(t, err)
			raw, err := io.ReadAll(io.NewSectionReader(backing, 0, info.Size()))
			require.NoError(t, err)
			require.Len(t, raw, int(info.Size()))

			return raw
		}

		// One Service.
		servicePermit, _, err := live.PrepareCreate(&l3bpb.PrepareCreateRequest{
			Kind: l3bpb.Kind_KIND_SERVICE.Enum(), Name: "s",
		})
		require.NoError(t, err)
		serviceToken, err := live.CreateService(&l3bpb.CreateServiceRequest{
			Name:   "s",
			Permit: servicePermit,
		})
		require.NoError(t, err)
		require.NotZero(t, serviceToken.Identity)
		service, err := live.ReadAcceptedService(t.Context(), "s")
		require.NoError(t, err)
		require.NotZero(t, service.Incarnation)

		// One virtual service with an explicit sixteen slots, no maximum
		// override, one authored IPv4 real with a nonzero port, short fields
		// and no socket.
		vsPermit, _, err := live.PrepareCreate(&l3bpb.PrepareCreateRequest{
			Kind: l3bpb.Kind_KIND_VIRTUAL_SERVICE.Enum(), Name: "v",
		})
		require.NoError(t, err)
		vsToken, err := live.CreateVirtualService(&l3bpb.CreateVirtualServiceRequest{
			Vs: &l3bpb.VirtualService{
				Name: "v",
				Key: &l3bpb.VsKey{
					Vip:  netip.MustParseAddr("192.0.2.1").AsSlice(),
					Port: proto.Uint32(80),
				},
				Parent: &l3bpb.ObjectRef{
					Name:        "s",
					Incarnation: binary.BigEndian.AppendUint64(nil, service.Incarnation),
				},
				Reals: &l3bpb.RealList{Members: []*l3bpb.Real{{
					Key: &l3bpb.RealKey{
						DestinationAddress: netip.MustParseAddr("198.51.100.1").AsSlice(),
						Port:               proto.Uint32(8080),
					},
				}}},
				Scheduler: l3bpb.Scheduler_SCHEDULER_WRR.Enum(),
			},
			InitialSessionSlots: proto.Uint32(16),
			Permit:              vsPermit,
		})
		require.NoError(t, err)
		require.NotZero(t, vsToken.Identity)
		virtual, err := live.ReadAcceptedVirtualService(t.Context(), "v")
		require.NoError(t, err)
		require.NotZero(t, virtual.Incarnation)

		// Direct create preflight negatives run BEFORE the positive and must
		// leave the complete backing untouched. Both permits are issued
		// before the reference image, because a grant itself is a shared
		// write.
		modulePermit, _, err := live.PrepareCreate(&l3bpb.PrepareCreateRequest{
			Kind: l3bpb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "cfg",
		})
		require.NoError(t, err)
		wrongKind, _, err := live.PrepareCreate(&l3bpb.PrepareCreateRequest{
			Kind: l3bpb.Kind_KIND_SERVICE.Enum(), Name: "cfg",
		})
		require.NoError(t, err)
		before := image()
		// A stale link: the binding names an incarnation the accepted virtual
		// service does not carry.
		_, err = live.CreateModuleConfig(&l3bpb.CreateModuleConfigRequest{
			Config: &l3bpb.ModuleConfig{
				Name: "cfg",
				Bindings: &l3bpb.BindingList{Members: []*l3bpb.ObjectRef{{
					Name:        "v",
					Incarnation: binary.BigEndian.AppendUint64(nil, virtual.Incarnation+1),
				}}},
			},
			Permit: modulePermit,
		})
		require.Error(t, err)
		require.True(t, bytes.Equal(before, image()),
			"a refused module config preflight must not touch the backing")
		// A same-name grant of another kind is not this create's admission.
		linked := &l3bpb.ModuleConfig{
			Name: "cfg",
			Bindings: &l3bpb.BindingList{Members: []*l3bpb.ObjectRef{{
				Name:        "v",
				Incarnation: binary.BigEndian.AppendUint64(nil, virtual.Incarnation),
			}}},
		}
		_, err = live.CreateModuleConfig(&l3bpb.CreateModuleConfigRequest{
			Config: linked, Permit: wrongKind,
		})
		require.ErrorIs(t, err, l3b.ErrPublisherV2PermitRefused)
		require.True(t, bytes.Equal(before, image()),
			"a wrong-kind grant must not touch the backing")
		// Unknown outer request fields are refused before anything is
		// observed: the direct create validates the whole request envelope,
		// not only the configuration.
		envelope, err := proto.Marshal(&l3bpb.CreateModuleConfigRequest{
			Config: linked, Permit: modulePermit,
		})
		require.NoError(t, err)
		envelope = append(envelope, 0x7a, 0x01, 'x')
		var carried l3bpb.CreateModuleConfigRequest
		require.NoError(t, proto.Unmarshal(envelope, &carried))
		_, err = live.CreateModuleConfig(&carried)
		require.ErrorContains(t, err, "unknown fields")
		require.True(t, bytes.Equal(before, image()),
			"an unknown-field preflight must not touch the backing")

		// A valid grant still succeeds.
		accepted, err := live.CreateModuleConfig(&l3bpb.CreateModuleConfigRequest{
			Config: linked, Permit: modulePermit,
		})
		require.NoError(t, err)
		require.Len(t, accepted.GetIncarnation(), 8)
		moduleIncarnation := binary.BigEndian.Uint64(accepted.GetIncarnation())
		require.NotZero(t, moduleIncarnation)
		require.Len(t, accepted.GetToken(), 16)
		require.Equal(t, binary.BigEndian.AppendUint64(nil, 1),
			accepted.GetToken()[:8])

		// A replay after the success must not append or advance a revision: the
		// name is already accepted, so the create refuses before any write.
		replayed, err := live.CreateModuleConfig(&l3bpb.CreateModuleConfigRequest{
			Config: linked, Permit: modulePermit,
		})
		require.ErrorIs(t, err, l3b.ErrPublisherV2AlreadyExists)
		require.Zero(t, replayed)

		// The writer stops normally; a failed or unknown stop would fail here.
		require.NoError(t, live.Stop())

		// The readback re-attaches the same backing through the test-only
		// duplicate, re-enters slot zero of the still-open epoch with the same
		// assigned incarnation, and reads through the enrolled guarded
		// boundary. If this route does not work, the test stops here.
		incarnation, err := authority.ParticipantIncarnation()
		require.NoError(t, err)
		launch, _, profile := publisherV2LaunchHandoff(t)
		reader, err := authority.AttachParticipant(backing, profile)
		require.NoError(t, err)
		require.NoError(t, reader.Enter(
			authority.PublisherV2ControlplaneSlot, launch.Epoch, incarnation,
		))
		root, err := reader.ResolveAcceptedSnapshotRoot(launch.Epoch)
		require.NoError(t, err)
		require.Len(t, root.Services, 1)
		require.Len(t, root.VirtualServices, 1)
		require.Len(t, root.ModuleConfigs, 1)
		require.Equal(t, "cfg", root.ModuleConfigs[0].Name)
		require.Equal(t, uint64(2), root.ServiceRevision)
		require.Equal(t, uint64(2), root.VirtualServiceRevision)
		require.Equal(t, uint64(2), root.ModuleConfigRevision,
			"only the one create advanced the module-config revision")

		read, found, err := reader.ReadAcceptedModuleConfig(launch.Epoch, "cfg")
		require.NoError(t, err)
		require.True(t, found)
		// The exact root row, record and export: the short cfg->v body is the
		// 26-byte export in the 32-byte padded region, so the sealed record is
		// exactly the 312-byte role-5 record the one local slot holds.
		require.Equal(t, root.ModuleConfigs[0].Record, read.Record)
		require.Equal(t, root.ModuleConfigs[0].MemberRevision, uint64(0))
		// The create's own answer and the independent reads agree on the
		// record identity: the response token's trailing eight bytes are the
		// identity both the root row and the guarded record read prove.
		require.Equal(t, binary.BigEndian.Uint64(accepted.GetToken()[8:]),
			read.Token.Identity)
		require.Equal(t, binary.BigEndian.Uint64(accepted.GetToken()[8:]),
			root.ModuleConfigs[0].Record.Identity)
		expectedExport, err := l3bpb.EncodeModuleConfigExport(linked)
		require.NoError(t, err)
		require.Equal(t, expectedExport, read.Export)
		require.Equal(t, 26, len(read.Export))
		require.Equal(t, uint64(312), read.RecordBytes)
		require.Equal(t, moduleIncarnation, read.Incarnation)
		// The exact link: the accepted virtual service by name, incarnation and
		// full reference.
		require.Equal(t, "v", read.Link.Name)
		require.Equal(t, virtual.Incarnation, read.Link.Incarnation)
		require.Equal(t, root.VirtualServices[0].Record, read.Link.VirtualService)
		// The token identity, the record incarnation and the publisher are
		// three distinct identities.
		require.NotEqual(t, read.Incarnation, read.Token.Identity)
		require.NotEqual(t, read.Incarnation, incarnation)
		require.NotEqual(t, read.Token.Identity, incarnation)
		require.Equal(t, moduleIncarnation, read.Incarnation)

		// Every accepted operation sealed a D2 receipt, and the receipt has
		// to answer with the accepted object incarnation, not with the
		// publisher process. The three creates took the first three journal
		// slots, so the independent attachment proves each sealed answer
		// against the object record that operation produced.
		require.NoError(t, reader.PinBlock11Capacity(launch.Receipts))
		serviceRecord, err := reader.ResolveServiceRecord(root.Services[0].Record)
		require.NoError(t, err)
		vsRecord, err := reader.ResolveVirtualServiceRecord(root.VirtualServices[0].Record)
		require.NoError(t, err)
		for _, expected := range []struct {
			name        string
			operation   uint64
			token       authority.MutationToken
			incarnation uint64
		}{
			{"s", 1, serviceToken, serviceRecord.Incarnation},
			{"v", 2, vsToken, vsRecord.Incarnation},
			{"cfg", 3, authority.MutationToken{Epoch: launch.Epoch, Identity: read.Token.Identity}, read.Incarnation},
		} {
			record, err := reader.JournalRecord(launch.Epoch, expected.operation-1)
			require.NoError(t, err)
			require.Equal(t, expected.operation, record.Operation, expected.name)
			require.Equal(t, expected.token.Identity, record.Accepted.Identity, expected.name)
			sealed, err := reader.JournalResolveD2(
				launch.Epoch, expected.operation-1, record.Operation,
			)
			require.NoError(t, err)
			require.Equal(t, expected.token, authority.MutationToken{
				Epoch: sealed.Epoch, Identity: sealed.Identity,
			}, expected.name)
			require.Equal(t, expected.incarnation, sealed.Incarnation,
				"%s: D2 answers with the accepted object incarnation", expected.name)
			require.NotEqual(t, incarnation, sealed.Incarnation,
				"%s: the publisher incarnation is not the accepted object", expected.name)
		}

		// No active head: the record's target head is still bound and UNUSED,
		// with sequence zero and an empty target, at its exact block-12 slot.
		writerOffset, _, ok := profile.BlockExtent(authority.PublisherV2WriterBlock)
		require.True(t, ok)
		geometry, ok := authority.Block12LayoutOf(launch.Writer)
		require.True(t, ok)
		headIndex := read.TargetHead.Identity - 1
		headOffset := writerOffset + geometry.TargetHeadsOffset + headIndex*80
		require.Equal(t, headOffset, read.TargetHead.Location)
		var head [80]byte
		_, err = backing.ReadAt(head[:], int64(headOffset))
		require.NoError(t, err)
		require.Equal(t, uint32(0x54484731), binary.NativeEndian.Uint32(head[8:12]))
		require.Equal(t, headIndex+1, binary.NativeEndian.Uint64(head[32:40]))
		require.Equal(t, read.Incarnation, binary.NativeEndian.Uint64(head[40:48]))
		require.Equal(t, uint64(0), binary.NativeEndian.Uint64(head[48:56]))
		require.Equal(t, uint64(0), binary.NativeEndian.Uint64(head[56:64]))
		require.Equal(t, make([]byte, 16), head[64:80], "head is UNUSED and targetless")

		// Leave the slot before the owner closes the epoch.
		reader.Leave()
		// A read whose enrollment was released is unavailable, never a known
		// refusal: the accepted write above must not become retryable through a
		// read that can no longer be proved.
		_, _, err = reader.ReadAcceptedModuleConfig(launch.Epoch, "cfg")
		require.ErrorIs(t, err, authority.ErrJournalUnavailable)
		require.NotErrorIs(t, err, authority.ErrJournalRefused)
		require.NoError(t, reader.Close())
		require.NoError(t, backing.Close())
	})
}

// Test_PublisherV2Authority_ClassifiesSeveralAcceptedOperations verifies that a
// closed epoch with more than one successful publication still classifies every
// publication as a normal drop.
//
// Each accepted operation moves the catalogue root, so only the last one is the
// current root; the earlier two are proved by the sealed predecessor chain, not
// by a direct compare. Without that proof the closed epoch is unresolved and a
// restart would treat three ordinary publications as work it cannot explain.
func Test_PublisherV2Authority_ClassifiesSeveralAcceptedOperations(t *testing.T) {
	runPublisherV2AuthorityClosed(t, func(live *l3b.PublisherV2Authority) {
		servicePermit, _, err := live.PrepareCreate(&l3bpb.PrepareCreateRequest{
			Kind: l3bpb.Kind_KIND_SERVICE.Enum(), Name: "s",
		})
		require.NoError(t, err)
		_, err = live.CreateService(&l3bpb.CreateServiceRequest{
			Name: "s", Permit: servicePermit,
		})
		require.NoError(t, err)
		service, err := live.ReadAcceptedService(t.Context(), "s")
		require.NoError(t, err)

		vsPermit, _, err := live.PrepareCreate(&l3bpb.PrepareCreateRequest{
			Kind: l3bpb.Kind_KIND_VIRTUAL_SERVICE.Enum(), Name: "v",
		})
		require.NoError(t, err)
		_, err = live.CreateVirtualService(&l3bpb.CreateVirtualServiceRequest{
			Vs: &l3bpb.VirtualService{
				Name: "v",
				Key: &l3bpb.VsKey{
					Vip:  netip.MustParseAddr("192.0.2.1").AsSlice(),
					Port: proto.Uint32(80),
				},
				Parent: &l3bpb.ObjectRef{
					Name:        "s",
					Incarnation: binary.BigEndian.AppendUint64(nil, service.Incarnation),
				},
				Reals: &l3bpb.RealList{Members: []*l3bpb.Real{{
					Key: &l3bpb.RealKey{
						DestinationAddress: netip.MustParseAddr("198.51.100.1").AsSlice(),
						Port:               proto.Uint32(8080),
					},
				}}},
				Scheduler: l3bpb.Scheduler_SCHEDULER_WRR.Enum(),
			},
			InitialSessionSlots: proto.Uint32(16),
			Permit:              vsPermit,
		})
		require.NoError(t, err)
		virtual, err := live.ReadAcceptedVirtualService(t.Context(), "v")
		require.NoError(t, err)

		modulePermit, _, err := live.PrepareCreate(&l3bpb.PrepareCreateRequest{
			Kind: l3bpb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "cfg",
		})
		require.NoError(t, err)
		_, err = live.CreateModuleConfig(&l3bpb.CreateModuleConfigRequest{
			Config: &l3bpb.ModuleConfig{
				Name: "cfg",
				Bindings: &l3bpb.BindingList{Members: []*l3bpb.ObjectRef{{
					Name:        "v",
					Incarnation: binary.BigEndian.AppendUint64(nil, virtual.Incarnation),
				}}},
			},
			Permit: modulePermit,
		})
		require.NoError(t, err)
	}, func(
		t *testing.T, owner *authority.InstanceOwner,
		profile *authority.InstanceProfile, receipts authority.Block11Capacity,
	) {
		epoch := authority.PublisherV2FreshEpoch
		require.True(t, owner.FinishFencedClose(epoch), "the closed epoch needs the fenced close")
		verdict, roots, err := owner.PrecheckClosedEpoch(profile, receipts, epoch)
		require.NoError(t, err)
		require.Equal(t, authority.ClosedRootsProved, verdict)
		require.Len(t, roots, 3)
		for _, row := range roots {
			require.Equal(t, authority.ClosedRootMatched, row.Verdict, "slot %d", row.Slot)
		}
		classified, slots, err := owner.ClassifyClosedEpoch(profile, receipts, epoch)
		require.NoError(t, err)
		require.Equal(t, authority.ClosedEpochClassified, classified)
		require.Len(t, slots, 3)
		for _, slot := range slots {
			require.Equal(t, authority.ClosedSlotNormal, slot.Verdict, "slot %d", slot.Slot)
		}
	})
}

// Test_PublisherV2Authority_ReleasesPlanOfFailedCreate verifies that a create
// that fails after its reservation but before its journal slot releases the
// plan: the same request, permit and journal index succeed on the retry, and the
// closed epoch has nothing unfinished.
func Test_PublisherV2Authority_ReleasesPlanOfFailedCreate(t *testing.T) {
	cut := errors.New("cut between the plan and the journal")
	runPublisherV2AuthorityClosed(t, func(live *l3b.PublisherV2Authority) {
		permit, _, err := live.PrepareCreate(&l3bpb.PrepareCreateRequest{
			Kind: l3bpb.Kind_KIND_SERVICE.Enum(), Name: "s",
		})
		require.NoError(t, err)
		request := &l3bpb.CreateServiceRequest{
			Name: "s", Permit: permit,
		}
		l3b.SetPublisherV2AfterPlanFault(t, func() error { return cut })
		_, err = live.CreateService(request)
		require.ErrorIs(t, err, cut)
		require.NotErrorIs(t, err, authority.ErrJournalRefused)
		l3b.SetPublisherV2AfterPlanFault(t, nil)

		token, err := live.CreateService(request)
		require.NoError(t, err, "the released plan leaves the same index plannable")
		require.NotZero(t, token.Identity)
	}, func(
		t *testing.T, owner *authority.InstanceOwner,
		profile *authority.InstanceProfile, receipts authority.Block11Capacity,
	) {
		epoch := authority.PublisherV2FreshEpoch
		require.True(t, owner.FinishFencedClose(epoch), "the closed epoch needs the fenced close")
		verdict, slots, err := owner.ClassifyClosedEpoch(profile, receipts, epoch)
		require.NoError(t, err)
		require.Equal(t, authority.ClosedEpochClassified, verdict)
		require.Len(t, slots, 1)
		require.Equal(t, authority.ClosedSlotNormal, slots[0].Verdict)
	})
}

// Test_PublisherV2Authority_StopReleasesAbandonedPlan verifies that a stop frees
// the cells a reservation left at the next journal index.
//
// The plan is published through the real planner and the writer stops before the
// slot exists, which is the residue a killed writer leaves. The stop has to
// release it: otherwise the epoch still reads an unfinished reservation and a
// restart cannot prove that nothing was in flight.
func Test_PublisherV2Authority_StopReleasesAbandonedPlan(t *testing.T) {
	runPublisherV2AuthorityClosed(t, func(live *l3b.PublisherV2Authority) {
		l3b.AbandonPublisherV2Plan(t, live)
	}, func(
		t *testing.T, owner *authority.InstanceOwner,
		profile *authority.InstanceProfile, receipts authority.Block11Capacity,
	) {
		epoch := authority.PublisherV2FreshEpoch
		require.True(t, owner.FinishFencedClose(epoch), "the closed epoch needs the fenced close")
		verdict, roots, err := owner.PrecheckClosedEpoch(profile, receipts, epoch)
		require.NoError(t, err)
		require.Equal(t, authority.ClosedRootsUndecided, verdict)
		require.Empty(t, roots)
		classified, slots, err := owner.ClassifyClosedEpoch(profile, receipts, epoch)
		require.NoError(t, err)
		require.Equal(t, authority.ClosedEpochUndecided, classified)
		require.Empty(t, slots)
	})
}

// Test_PublisherV2Authority_UpdatesRealState verifies one successful
// state-changing update of a created version.
//
// The local profile retains exactly one O09 successor per version, so the test
// makes one mutation and then proves the state landed: the repeat of the same
// request is a no-op that answers the same token, and the no-op is decided by
// reading the successor's sealed payload, not by replaying the request.
func Test_PublisherV2Authority_UpdatesRealState(t *testing.T) {
	runPublisherV2Authority(t, func(live *l3b.PublisherV2Authority) {
		servicePermit, _, err := live.PrepareCreate(&l3bpb.PrepareCreateRequest{
			Kind: l3bpb.Kind_KIND_SERVICE.Enum(), Name: "s",
		})
		require.NoError(t, err)
		_, err = live.CreateService(&l3bpb.CreateServiceRequest{
			Name: "s", Permit: servicePermit,
		})
		require.NoError(t, err)
		service, err := live.ReadAcceptedService(t.Context(), "s")
		require.NoError(t, err)
		vsPermit, _, err := live.PrepareCreate(&l3bpb.PrepareCreateRequest{
			Kind: l3bpb.Kind_KIND_VIRTUAL_SERVICE.Enum(), Name: "v",
		})
		require.NoError(t, err)
		_, err = live.CreateVirtualService(&l3bpb.CreateVirtualServiceRequest{
			Vs: &l3bpb.VirtualService{
				Name: "v",
				Key: &l3bpb.VsKey{
					Vip:  netip.MustParseAddr("192.0.2.1").AsSlice(),
					Port: proto.Uint32(80),
				},
				Parent: &l3bpb.ObjectRef{
					Name:        "s",
					Incarnation: binary.BigEndian.AppendUint64(nil, service.Incarnation),
				},
				Reals: &l3bpb.RealList{Members: []*l3bpb.Real{{
					Key: &l3bpb.RealKey{
						DestinationAddress: netip.MustParseAddr("198.51.100.1").AsSlice(),
						Port:               proto.Uint32(8080),
					},
					InitialWeight: proto.Uint32(1),
				}}},
				Scheduler: l3bpb.Scheduler_SCHEDULER_WRR.Enum(),
			},
			InitialSessionSlots: proto.Uint32(16),
			Permit:              vsPermit,
		})
		require.NoError(t, err)
		accepted, err := live.ReadAcceptedVirtualService(t.Context(), "v")
		require.NoError(t, err)
		// The create spends one identity per authored real before the version's
		// own, so the single real is the identity just below the version.
		realIncarnation := accepted.Incarnation - 1
		update := func(expected authority.MutationToken, enabled bool) authority.MutationToken {
			token := binary.BigEndian.AppendUint64(nil, expected.Epoch)
			token = binary.BigEndian.AppendUint64(token, expected.Identity)
			result, err := live.UpdateRealServerState(&l3bpb.UpdateRealServerStateRequest{
				Name:          "v",
				ExpectedToken: token,
				Targets: []*l3bpb.SetState{{
					Real: &l3bpb.RealRef{
						Key: &l3bpb.RealKey{
							DestinationAddress: netip.MustParseAddr("198.51.100.1").AsSlice(),
							Port:               proto.Uint32(8080),
						},
						Incarnation: binary.BigEndian.AppendUint64(nil, realIncarnation),
					},
					Enabled: &enabled,
				}},
			})
			require.NoError(t, err)

			return result
		}
		changed := update(accepted.Token, true)
		require.NotEqual(t, accepted.Token.Identity, changed.Identity,
			"a change answers a new version token")
		read, err := live.ReadAcceptedVirtualService(t.Context(), "v")
		require.NoError(t, err)
		require.Equal(t, changed, read.Token)
		// The successor's sealed payload says the real is enabled: the repeat is
		// a no-op that reads the state back and answers the same token. A
		// successor whose payload still carried the old state would need a third
		// payload record here, which the local profile does not hold.
		repeat := update(changed, true)
		require.Equal(t, changed, repeat,
			"the no-op proves the successor payload carries the requested state")
	})
}

// Test_UpdateRealServerState_NameValidationOrder verifies that a direct update
// checks targets first and refuses a bad name before encoding or lookup.
func Test_UpdateRealServerState_NameValidationOrder(t *testing.T) {
	runPublisherV2Authority(t, func(owner *l3b.PublisherV2Authority) {
		// The zero version identity would fail canonical encoding if it were reached.
		token := binary.BigEndian.AppendUint64(nil, 1)
		token = binary.BigEndian.AppendUint64(token, 0)
		for _, tc := range []struct {
			name   string
			target *l3bpb.SetState
			want   string
		}{
			{"invalid target precedes invalid name", &l3bpb.SetState{}, "a target has no real"},
			{"valid target reaches name check before encoding", &l3bpb.SetState{
				Real: &l3bpb.RealRef{
					Key:         &l3bpb.RealKey{DestinationAddress: []byte{10, 0, 0, 1}},
					Incarnation: binary.BigEndian.AppendUint64(nil, 1),
				},
				Enabled: new(true),
			}, "name must be at most 79 bytes"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				result, err := owner.UpdateRealServerState(&l3bpb.UpdateRealServerStateRequest{
					Name: strings.Repeat("a", 80), ExpectedToken: token, Targets: []*l3bpb.SetState{tc.target},
				})
				require.EqualError(t, err, tc.want)
				require.Zero(t, result)
			})
		}
	})
}

// runPublisherV2Authority runs checks in an admitted writer with a ready reader
// and verifies that the cohort drains after the writer stops.
func runPublisherV2Authority(t *testing.T, run func(*l3b.PublisherV2Authority)) {
	t.Helper()
	runPublisherV2AuthorityClosed(t, run, nil)
}

// runPublisherV2AuthorityClosed also hands the closed owner to after, once the
// writer and reader exited and the epoch was closed normally, so a check can
// prove the closed epoch through the same fenced close a restart uses.
func runPublisherV2AuthorityClosed(
	t *testing.T, run func(*l3b.PublisherV2Authority),
	after func(*testing.T, *authority.InstanceOwner, *authority.InstanceProfile, authority.Block11Capacity),
) {
	t.Helper()
	const controlplaneMarker = "l3b-publisher-v2-authority-child"
	const dataplaneMarker = "l3b-publisher-v2-dataplane-child"
	launch, _, profile := publisherV2LaunchHandoff(t)

	switch os.Args[len(os.Args)-1] {
	case controlplaneMarker:
		_, childCfg, _ := publisherV2LaunchHandoff(t)
		live, err := l3b.BootstrapPublisherV2Authority(childCfg)
		require.NoError(t, err)
		require.NotNil(t, live)
		run(live)
		_, err = io.WriteString(os.Stdout, "l3b publisher v2 bound\n")
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, bufio.NewReader(os.Stdin))
		require.NoError(t, err)
		require.NoError(t, live.Stop())
		require.NoError(t, live.Stop())
		return
	case dataplaneMarker:
		incarnation, err := authority.ParticipantIncarnation()
		require.NoError(t, err)
		backing, err := authority.ReceiveBacking(3)
		require.NoError(t, err)
		participant, err := authority.AttachParticipant(backing, profile)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, participant.Close()) })
		require.NoError(t, participant.Enter(authority.PublisherV2DataplaneSlot, launch.Epoch, incarnation))
		// The live dataplane publishes this after its worker path starts; the
		// control plane refuses to admit without it.
		require.True(t, testutils.MarkPublisherV2Ready(participant, profile, backing.Fd(), launch.Epoch, incarnation, 1))
		require.NoError(t, backing.Close())
		_, err = io.WriteString(os.Stdout, "l3b publisher v2 reader enrolled\n")
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, bufio.NewReader(os.Stdin))
		require.NoError(t, err)
		participant.Leave()
		return
	}

	encoded, err := authority.EncodePublisherV2Launch(launch)
	require.NoError(t, err)
	t.Setenv(authority.PublisherV2LaunchEnv, encoded)

	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	executable, err := os.Executable()
	require.NoError(t, err)

	// The reader enrolls first: the writer refuses to admit a cohort whose
	// reader of the same epoch is absent.
	readerInput, readerRelease, err := os.Pipe()
	require.NoError(t, err)
	defer readerInput.Close()
	defer readerRelease.Close()
	readerReady, readerOutput, err := os.Pipe()
	require.NoError(t, err)
	defer readerReady.Close()
	defer readerOutput.Close()
	reader, err := owner.StartParticipant(
		int(authority.PublisherV2DataplaneSlot), executable,
		[]string{executable, "-test.run=^" + t.Name() + "$", "--", dataplaneMarker},
		[3]*os.File{readerInput, readerOutput, readerOutput},
	)
	if reader != nil {
		t.Cleanup(func() {
			_ = reader.Kill()
			_, _ = reader.Wait()
		})
	}
	require.NoError(t, err)
	readerWatchdog := time.AfterFunc(10*time.Second, func() { _ = reader.Kill() })
	defer readerWatchdog.Stop()
	require.NoError(t, readerOutput.Close())
	readerMarker, err := bufio.NewReader(readerReady).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "l3b publisher v2 reader enrolled\n", readerMarker)

	// A test-only duplicate of the backing follows the FD4 manifest on FD5,
	// so a check inside the control-plane child can re-attach the same bytes
	// after the writer stopped, through the existing extra-file mechanism.
	backingDuplicate, err := owner.BackingDescriptor()
	require.NoError(t, err)
	defer backingDuplicate.Close()

	input, release, err := os.Pipe()
	require.NoError(t, err)
	defer input.Close()
	defer release.Close()
	ready, output, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	defer output.Close()
	process, err := owner.StartParticipantWithFiles(
		0, executable,
		[]string{executable, "-test.run=^" + t.Name() + "$", "--", controlplaneMarker},
		[3]*os.File{input, output, output},
		[]*os.File{workerManifestFixture(t, int(launch.Workers)), backingDuplicate},
	)
	if process != nil {
		t.Cleanup(func() {
			_ = process.Kill()
			_, _ = process.Wait()
		})
	}
	require.NoError(t, err)
	watchdog := time.AfterFunc(10*time.Second, func() { _ = process.Kill() })
	defer watchdog.Stop()

	require.NoError(t, output.Close())
	markerLines := bufio.NewReader(ready)
	marker, err := markerLines.ReadString('\n')
	require.NoError(t, err)
	if marker != "l3b publisher v2 bound\n" {
		remainder, _ := io.ReadAll(markerLines)
		t.Fatalf("control plane child failed before it bound: %s%s", marker, remainder)
	}

	require.NoError(t, release.Close())
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
	require.NoError(t, readerRelease.Close())
	readerExit, err := reader.Wait()
	require.NoError(t, err)
	require.True(t, readerExit.Success())
	require.True(t, owner.FinishClose(launch.Epoch), "the stopped cohort left the epoch drained")
	if after != nil {
		after(t, owner, profile, launch.Receipts)
	}
}

// Test_BootstrapPublisherV2Authority_RefusesWithGuest verifies that the two
// launch paths are mutually exclusive on the control-plane side.
func Test_BootstrapPublisherV2Authority_RefusesWithGuest(t *testing.T) {
	launch, cfg, _ := publisherV2LaunchHandoff(t)
	encoded, err := authority.EncodePublisherV2Launch(launch)
	require.NoError(t, err)
	t.Setenv(authority.PublisherV2LaunchEnv, encoded)
	t.Setenv(authority.GuestInstanceEnv, "1")

	live, err := l3b.BootstrapPublisherV2Authority(cfg)
	require.Nil(t, live)
	require.ErrorContains(t, err, "mutually exclusive")
}

// Test_BootstrapGuestAuthority_RefusesWithV2Launch verifies the other direction:
// a v2 envelope is not read by the guest bootstrap.
func Test_BootstrapGuestAuthority_RefusesWithV2Launch(t *testing.T) {
	launch, _, _ := publisherV2LaunchHandoff(t)
	encoded, err := authority.EncodePublisherV2Launch(launch)
	require.NoError(t, err)
	t.Setenv(authority.PublisherV2LaunchEnv, encoded)

	bootstrapped, err := l3b.BootstrapGuestAuthority()
	require.False(t, bootstrapped)
	require.ErrorContains(t, err, "mutually exclusive")
}

// Test_BootstrapPublisherV2Authority_RequiresTheReader verifies that the writer
// does not admit a cohort whose dataplane participant of the same epoch is absent.
func Test_BootstrapPublisherV2Authority_RequiresTheReader(t *testing.T) {
	const childMarker = "l3b-publisher-v2-no-reader-child"
	launch, _, profile := publisherV2LaunchHandoff(t)

	if os.Args[len(os.Args)-1] == childMarker {
		_, childCfg, _ := publisherV2LaunchHandoff(t)
		live, err := l3b.BootstrapPublisherV2Authority(childCfg)
		require.Nil(t, live)
		require.ErrorContains(t, err, "no enrolled dataplane participant")
		_, err = io.WriteString(os.Stdout, "l3b publisher v2 reader required\n")
		require.NoError(t, err)
		return
	}

	encoded, err := authority.EncodePublisherV2Launch(launch)
	require.NoError(t, err)
	t.Setenv(authority.PublisherV2LaunchEnv, encoded)
	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	ready, output, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	defer output.Close()
	executable, err := os.Executable()
	require.NoError(t, err)
	process, err := owner.StartParticipantWithFiles(
		0, executable,
		[]string{executable, "-test.run=^" + t.Name() + "$", "--", childMarker},
		[3]*os.File{os.Stdin, output, output},
		[]*os.File{workerManifestFixture(t, int(launch.Workers))},
	)
	if process != nil {
		t.Cleanup(func() {
			_ = process.Kill()
			_, _ = process.Wait()
		})
	}
	require.NoError(t, err)
	watchdog := time.AfterFunc(10*time.Second, func() { _ = process.Kill() })
	defer watchdog.Stop()
	require.NoError(t, output.Close())
	marker, err := bufio.NewReader(ready).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "l3b publisher v2 reader required\n", marker)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
}

// Test_BootstrapPublisherV2Authority_RequiresTheReadyReader verifies that an
// enrolled but not started dataplane participant is not enough: registration is
// not readiness, so the writer does not admit.
func Test_BootstrapPublisherV2Authority_RequiresTheReadyReader(t *testing.T) {
	const readerMarker = "l3b-publisher-v2-unready-reader"
	const writerMarker = "l3b-publisher-v2-unready-writer"
	launch, _, profile := publisherV2LaunchHandoff(t)

	switch os.Args[len(os.Args)-1] {
	case readerMarker:
		incarnation, err := authority.ParticipantIncarnation()
		require.NoError(t, err)
		backing, err := authority.ReceiveBacking(3)
		require.NoError(t, err)
		participant, err := authority.AttachParticipant(backing, profile)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, participant.Close()) })
		require.NoError(t, participant.Enter(authority.PublisherV2DataplaneSlot, launch.Epoch, incarnation))
		require.NoError(t, backing.Close())
		_, err = io.WriteString(os.Stdout, "l3b publisher v2 reader enrolled only\n")
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, bufio.NewReader(os.Stdin))
		require.NoError(t, err)
		participant.Leave()
		return
	case writerMarker:
		_, childCfg, _ := publisherV2LaunchHandoff(t)
		live, err := l3b.BootstrapPublisherV2Authority(childCfg)
		require.Nil(t, live)
		require.ErrorContains(t, err, "no ready dataplane participant")
		_, err = io.WriteString(os.Stdout, "l3b publisher v2 readiness required\n")
		require.NoError(t, err)
		return
	}

	encoded, err := authority.EncodePublisherV2Launch(launch)
	require.NoError(t, err)
	t.Setenv(authority.PublisherV2LaunchEnv, encoded)
	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	executable, err := os.Executable()
	require.NoError(t, err)

	readerInput, readerRelease, err := os.Pipe()
	require.NoError(t, err)
	defer readerInput.Close()
	defer readerRelease.Close()
	readerReady, readerOutput, err := os.Pipe()
	require.NoError(t, err)
	defer readerReady.Close()
	defer readerOutput.Close()
	reader, err := owner.StartParticipant(
		int(authority.PublisherV2DataplaneSlot), executable,
		[]string{executable, "-test.run=^" + t.Name() + "$", "--", readerMarker},
		[3]*os.File{readerInput, readerOutput, readerOutput},
	)
	if reader != nil {
		t.Cleanup(func() {
			_ = reader.Kill()
			_, _ = reader.Wait()
		})
	}
	require.NoError(t, err)
	watchdog := time.AfterFunc(10*time.Second, func() { _ = reader.Kill() })
	defer watchdog.Stop()
	require.NoError(t, readerOutput.Close())
	line, err := bufio.NewReader(readerReady).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "l3b publisher v2 reader enrolled only\n", line)

	ready, output, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	defer output.Close()
	process, err := owner.StartParticipantWithFiles(
		0, executable,
		[]string{executable, "-test.run=^" + t.Name() + "$", "--", writerMarker},
		[3]*os.File{os.Stdin, output, output},
		[]*os.File{workerManifestFixture(t, int(launch.Workers))},
	)
	if process != nil {
		t.Cleanup(func() {
			_ = process.Kill()
			_, _ = process.Wait()
		})
	}
	require.NoError(t, err)
	writerWatchdog := time.AfterFunc(10*time.Second, func() { _ = process.Kill() })
	defer writerWatchdog.Stop()
	require.NoError(t, output.Close())
	marker, err := bufio.NewReader(ready).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "l3b publisher v2 readiness required\n", marker)
	exit, err := process.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
	require.NoError(t, readerRelease.Close())
	_, err = reader.Wait()
	require.NoError(t, err)
}
