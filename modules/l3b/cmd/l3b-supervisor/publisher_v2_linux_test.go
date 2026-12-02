package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

func publisherV2LaunchFixtureForSupervisor(t *testing.T) authority.PublisherV2Launch {
	t.Helper()

	return authority.PublisherV2Launch{
		Epoch:        1,
		Instance:     42,
		Participants: 2,
		Guards:       10,
		Workers:      1,
		Receipts: authority.Block11Capacity{
			MutationSlots:   4,
			EpochRecoveries: 1,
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
}

// Test_RunPublisherV2_RequiresLaunchEnvelope verifies that the launch refuses
// before it creates a backing when no exact profile was handed to it, and that a
// present but broken envelope never falls back.
func Test_RunPublisherV2_RequiresLaunchEnvelope(t *testing.T) {
	prior, had := os.LookupEnv(authority.PublisherV2LaunchEnv)
	require.NoError(t, os.Unsetenv(authority.PublisherV2LaunchEnv))
	t.Cleanup(func() {
		if had {
			require.NoError(t, os.Setenv(authority.PublisherV2LaunchEnv, prior))
		}
	})
	err := runPublisherV2(t.Context(), "", "", "controlplane", "controlplane.yaml")
	require.ErrorContains(t, err, "no launch envelope")

	t.Setenv(authority.PublisherV2LaunchEnv, "")
	err = runPublisherV2(t.Context(), "", "", "controlplane", "controlplane.yaml")
	require.ErrorContains(t, err, "publisher_v2 launch is empty")

	t.Setenv(authority.PublisherV2LaunchEnv, "{")
	err = runPublisherV2(t.Context(), "", "", "controlplane", "controlplane.yaml")
	require.ErrorContains(t, err, "publisher_v2 launch")
}

// Test_RunPublisherV2_RefusesAnotherEpoch verifies that a launch naming an epoch a
// fresh owner does not open is refused before the backing is created.
func Test_RunPublisherV2_RefusesAnotherEpoch(t *testing.T) {
	launch := publisherV2LaunchFixtureForSupervisor(t)
	launch.Epoch = 2
	encoded, err := authority.EncodePublisherV2Launch(launch)
	require.NoError(t, err)
	t.Setenv(authority.PublisherV2LaunchEnv, encoded)

	err = runPublisherV2(t.Context(), "", "", "controlplane", "controlplane.yaml")
	require.ErrorContains(t, err, "is not the fresh epoch")
}

// Test_SealedDescriptor_IsSealed verifies that the handoff descriptors are sealed
// after the supervisor wrote them: a child cannot grow, shrink or rewrite them.
func Test_SealedDescriptor_IsSealed(t *testing.T) {
	file, err := sealedDescriptor("test-sealed", []byte("payload"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })

	payload, err := io.ReadAll(file)
	require.NoError(t, err)
	require.Equal(t, "payload", string(payload))

	_, err = file.Write([]byte("more"))
	require.ErrorIs(t, err, unix.EPERM)
	require.ErrorIs(t, unix.Ftruncate(int(file.Fd()), 1), unix.EPERM)
}

// supervisorManifestPrefix builds one canonical manifest prefix for the stubs
// below: one worker, one assignment, no trailer.
func supervisorManifestPrefix() []byte {
	var buffer bytes.Buffer
	put32 := func(value uint32) {
		var word [4]byte
		binary.BigEndian.PutUint32(word[:], value)
		buffer.Write(word[:])
	}
	total := authority.WorkerManifestPrefixBytes + 24 +
		authority.WorkerManifestTrailerBytes
	buffer.WriteString(authority.WorkerAssignmentTag)
	put32(uint32(total))
	put32(1)
	put32(1)
	put32(0)
	put32(0)
	var half [2]byte
	binary.BigEndian.PutUint16(half[:], 1)
	buffer.Write(half[:])
	binary.BigEndian.PutUint16(half[:], 0)
	buffer.Write(half[:])
	put32(1)
	put32(0)
	put32(7)
	buffer.Write([]byte{1, 0, 0, 0})

	return buffer.Bytes()
}

// Test_ReadManifestPrefix verifies that the descriptor-only run reads the
// configuration from the inherited descriptor and returns exactly the prefix its
// header declares.
func Test_ReadManifestPrefix(t *testing.T) {
	prefix := supervisorManifestPrefix()
	prefixPath := filepath.Join(t.TempDir(), "prefix")
	require.NoError(t, os.WriteFile(prefixPath, prefix, 0o644))
	// The stub fails unless descriptor 3 actually carries the sealed config, so
	// the test proves the descriptor is read and not only that a constant is
	// printed.
	script := fmt.Sprintf(
		"#!/bin/sh\nread -r line <&3 || exit 9\ncat '%s'\n", prefixPath,
	)
	path := filepath.Join(t.TempDir(), "dataplane")
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))

	snapshot, err := sealedDescriptor("test-snapshot", []byte("workers: []\n"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, snapshot.Close()) })
	description, err := openSealedDescription(snapshot)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, description.Close()) })

	read, err := readManifestPrefix(path, description)
	require.NoError(t, err)
	require.Equal(t, prefix, read)

	// An empty descriptor is not a configuration: the child refuses, so the
	// preflight cannot fall back to an empty manifest.
	empty, err := sealedDescriptor("test-empty", nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, empty.Close()) })
	emptyDescription, err := openSealedDescription(empty)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, emptyDescription.Close()) })
	_, err = readManifestPrefix(path, emptyDescription)
	require.Error(t, err)
}

// Test_ReadManifestPrefix_RefusesExcessOutput verifies that the refusal stops
// reading and closes the read end before waiting, and that the refusal is the
// trailing-byte one rather than any launch failure.
//
// The stub prints a valid prefix and then writes without end, so the child keeps
// the pipe full whatever the pipe capacity is. A supervisor that waited with the
// read end open would not return. The time bound below belongs to this test only:
// production code has no deadline on the preflight read, and none was added.
func Test_ReadManifestPrefix_RefusesExcessOutput(t *testing.T) {
	prefixPath := filepath.Join(t.TempDir(), "prefix")
	require.NoError(t, os.WriteFile(prefixPath, supervisorManifestPrefix(), 0o644))
	script := fmt.Sprintf(
		"#!/bin/sh\ncat '%s'\nexec yes\n", prefixPath,
	)
	path := filepath.Join(t.TempDir(), "dataplane")
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))

	snapshot, err := sealedDescriptor("test-snapshot", []byte("workers: []\n"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, snapshot.Close()) })
	description, err := openSealedDescription(snapshot)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, description.Close()) })

	done := make(chan error, 1)
	go func() {
		_, err := readManifestPrefix(path, description)
		done <- err
	}()
	select {
	case err := <-done:
		// The specific refusal, so a start or exit error cannot pass for the
		// trailing-byte one.
		require.ErrorContains(t, err, "trailing bytes")
	case <-time.After(10 * time.Second):
		t.Fatal("readManifestPrefix did not stop reading excess output")
	}
}

// Test_OpenSealedDescription_IndependentOffsets verifies that each handoff gets a
// read-only description of its own: reading one does not move another, and none of
// them can write.
func Test_OpenSealedDescription_IndependentOffsets(t *testing.T) {
	sealed, err := sealedDescriptor("test-snapshot", []byte("payload"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sealed.Close()) })

	first, err := openSealedDescription(sealed)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, first.Close()) })
	second, err := openSealedDescription(sealed)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Close()) })

	// The first reader reaches the end of the object; the second still starts at
	// its beginning, which is the property the sequential handoff depends on.
	one, err := io.ReadAll(first)
	require.NoError(t, err)
	require.Equal(t, "payload", string(one))
	two, err := io.ReadAll(second)
	require.NoError(t, err)
	require.Equal(t, "payload", string(two))

	flags, err := unix.FcntlInt(second.Fd(), unix.F_GETFL, 0)
	require.NoError(t, err)
	require.Equal(t, unix.O_RDONLY, flags&unix.O_ACCMODE)
	seals, err := unix.FcntlInt(second.Fd(), unix.F_GET_SEALS, 0)
	require.NoError(t, err)
	require.Equal(t, unix.F_SEAL_SEAL|unix.F_SEAL_SHRINK|unix.F_SEAL_GROW|unix.F_SEAL_WRITE,
		seals&(unix.F_SEAL_SEAL|unix.F_SEAL_SHRINK|unix.F_SEAL_GROW|unix.F_SEAL_WRITE))
	_, err = second.Write([]byte("more"))
	require.Error(t, err)
}

// Test_AwaitAssignmentAck verifies that only the exact acknowledgement line for
// the sealed digest is accepted, with nothing after it.
func Test_AwaitAssignmentAck(t *testing.T) {
	digest := make([]byte, 32)
	for index := range digest {
		digest[index] = byte(index)
	}
	acknowledge := func(t *testing.T, body string) *os.File {
		t.Helper()
		reader, writer, err := os.Pipe()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		go func() {
			_, _ = writer.WriteString(body)
			_ = writer.Close()
		}()

		return reader
	}

	require.NoError(t, awaitAssignmentAck(
		acknowledge(t, authority.FormatWorkerAssignmentAck(digest)), digest,
	))
	// Another digest is a refusal, not an accepted identity.
	require.Error(t, awaitAssignmentAck(
		acknowledge(t, authority.FormatWorkerAssignmentAck(make([]byte, 32))), digest,
	))
	// A line with anything after it is not one acknowledgement.
	require.Error(t, awaitAssignmentAck(
		acknowledge(t, authority.FormatWorkerAssignmentAck(digest)+"extra\n"), digest,
	))
	// An empty pipe is a refusal too, not an assumed agreement.
	require.Error(t, awaitAssignmentAck(acknowledge(t, ""), digest))
}

// Test_PublisherV2ExitError verifies that an exit is reported by its status and
// that only a zero status after the stop was requested is not an error.
func Test_PublisherV2ExitError(t *testing.T) {
	require.NoError(t, publisherV2ExitError("controlplane", 0, nil, true))
	require.ErrorContains(t, publisherV2ExitError("controlplane", 1, nil, true), "status 1")
	require.ErrorContains(t, publisherV2ExitError("controlplane", 0, nil, false), "before shutdown")
	require.ErrorContains(t, publisherV2ExitError("controlplane", 2, nil, true), "status 2")
	require.ErrorContains(t, publisherV2ExitError("controlplane", -1, os.ErrProcessDone, true), "wait")
}
