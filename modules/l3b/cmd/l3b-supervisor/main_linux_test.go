package main

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// Test_ExpectedWorkers_RequiresExactGuardFormula verifies that only the frozen
// control-plus-per-worker guard equation produces a launch cohort.
func Test_ExpectedWorkers_RequiresExactGuardFormula(t *testing.T) {
	for _, tc := range []struct {
		name    string
		guards  uint32
		workers uint32
		valid   bool
	}{
		{name: "one worker", guards: 10, workers: 1, valid: true},
		{name: "two workers", guards: 16, workers: 2, valid: true},
		{name: "control guards only", guards: 4},
		{name: "partial worker guards", guards: 15},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workers, err := expectedWorkers(tc.guards)
			if tc.valid {
				require.NoError(t, err)
				require.Equal(t, tc.workers, workers)
				return
			}
			require.Error(t, err)
		})
	}
}

// Test_AwaitAssignmentProof_RequiresExactLine verifies that CP launch cannot
// follow a truncated, extended or different digest acknowledgement.
func Test_AwaitAssignmentProof_RequiresExactLine(t *testing.T) {
	for _, tc := range []struct {
		name    string
		actual  string
		wantErr bool
	}{
		{name: "exact", actual: "proof\n"},
		{name: "truncated", actual: "proof", wantErr: true},
		{name: "extended", actual: "proof\nextra", wantErr: true},
		{name: "different", actual: "other\n", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			require.NoError(t, err)
			_, err = writer.WriteString(tc.actual)
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			err = awaitAssignmentProof(
				t.Context(),
				reader,
				[]byte("proof\n"),
			)
			require.NoError(t, reader.Close())
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

// Test_AssignmentManifest_UsesSealedConfig verifies that descriptor-only
// preflight accepts only the canonical bounded prefix and seals its digest.
func Test_AssignmentManifest_UsesSealedConfig(t *testing.T) {
	prefix, err := hex.DecodeString(
		"4c3342574441310000000068000000020000000200000000" +
			"000000000003000100000001000000000000000001000000" +
			"000000010004000000000001000000000000000101000000",
	)
	require.NoError(t, err)
	config, err := createSealedFile("assignment-config", prefix)
	require.NoError(t, err)
	defer config.Close()
	scriptPath := filepath.Join(t.TempDir(), "dataplane-prefix")
	require.NoError(t, os.WriteFile(
		scriptPath,
		[]byte("#!/bin/sh\ncat <&4\n"),
		0o700,
	))
	dataplane, err := os.Open(scriptPath)
	require.NoError(t, err)
	defer dataplane.Close()
	manifestFile, proof, err := assignmentManifest(
		t.Context(),
		dataplane,
		config,
		2,
	)
	require.NoError(t, err)
	defer manifestFile.Close()
	manifest, err := authority.ReadWorkerAssignmentManifest(manifestFile, 2)
	require.NoError(t, err)
	require.Len(t, manifest.Workers, 2)
	require.Equal(
		t,
		[]byte("d3e16390ea2c7baef9567e8cf1cd296ddc0f6871ba994a38e395ceb700cb6390\n"),
		proof,
	)
}
