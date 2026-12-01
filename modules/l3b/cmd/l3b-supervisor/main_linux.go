package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

func main() {
	dual := len(os.Args) == 8 && os.Args[1] == "--publisher-dp"
	if len(os.Args) != 5 && !dual {
		fmt.Fprintln(os.Stderr, "usage: l3b-supervisor DATAPLANE DATAPLANE_CONFIG CONTROLPLANE CONTROLPLANE_CONFIG")
		fmt.Fprintln(os.Stderr, "   or: l3b-supervisor --publisher OWNER_PROFILE CONTROLPLANE CONTROLPLANE_CONFIG")
		fmt.Fprintln(os.Stderr, "   or: l3b-supervisor --publisher-dp OWNER_PROFILE DP_PROFILE DATAPLANE DP_CONFIG CONTROLPLANE CP_CONFIG")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	var err error
	if dual {
		err = runPublisher(ctx, os.Args[2], os.Args[6], os.Args[7], os.Args[3:6])
	} else {
		err = run(ctx, os.Args[1], os.Args[2], os.Args[3], os.Args[4])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type publisherProfile struct {
	Instance             uint64
	Participants, Guards uint32
	Claims               uint32   `yaml:"claims_per_participant"`
	Blocks               []uint64 `yaml:"block_bytes"`
}

const assignmentProofTimeout = 30 * time.Second

type boundedOutput struct {
	bytes.Buffer
	limit int
}

func (m *boundedOutput) Write(data []byte) (int, error) {
	remaining := m.limit - m.Len()
	if remaining <= 0 {
		return 0, errors.New("worker assignment manifest exceeds the launch bound")
	}
	if len(data) > remaining {
		written, _ := m.Buffer.Write(data[:remaining])
		return written, errors.New("worker assignment manifest exceeds the launch bound")
	}
	return m.Buffer.Write(data)
}

func expectedWorkers(guards uint32) (uint32, error) {
	const controlGuards = 4
	const guardsPerWorker = 6
	if guards <= controlGuards || (guards-controlGuards)%guardsPerWorker != 0 {
		return 0, errors.New("publisher guard extent does not encode a worker cohort")
	}
	return (guards - controlGuards) / guardsPerWorker, nil
}

func createSealedFile(name string, data []byte) (_ *os.File, err error) {
	descriptor, err := unix.MemfdCreate(
		name,
		unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING,
	)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(descriptor), name)
	defer func() {
		if err != nil {
			err = errors.Join(err, file.Close())
		}
	}()
	if _, err = io.Copy(file, bytes.NewReader(data)); err != nil {
		return nil, err
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	_, err = unix.FcntlInt(
		file.Fd(),
		unix.F_ADD_SEALS,
		unix.F_SEAL_GROW|unix.F_SEAL_SHRINK|unix.F_SEAL_WRITE|unix.F_SEAL_SEAL,
	)
	if err != nil {
		return nil, err
	}
	return file, nil
}

func assignmentManifest(
	ctx context.Context,
	dataplane *os.File,
	config *os.File,
	workers uint32,
) (*os.File, []byte, error) {
	if _, err := config.Seek(0, io.SeekStart); err != nil {
		return nil, nil, err
	}
	output := &boundedOutput{
		limit: authority.WorkerAssignmentManifestMaxBytes -
			authority.WorkerAssignmentManifestDigestBytes,
	}
	preflightContext, cancelPreflight := context.WithTimeout(
		ctx,
		assignmentProofTimeout,
	)
	defer cancelPreflight()
	command := exec.CommandContext(
		preflightContext,
		"/proc/self/fd/3",
		"--config-fd",
		"4",
		"--assignment-prefix",
	)
	command.ExtraFiles = []*os.File{dataplane, config}
	command.Stdout = output
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		return nil, nil, fmt.Errorf("derive dataplane worker assignments: %w", err)
	}
	prefix := append([]byte(nil), output.Bytes()...)
	if _, err := authority.ParseWorkerAssignmentManifestPrefix(prefix, workers); err != nil {
		return nil, nil, err
	}
	digest := sha256.Sum256(prefix)
	payload := append(prefix, digest[:]...)
	file, err := createSealedFile("l3b-worker-assignment-manifest", payload)
	if err != nil {
		return nil, nil, err
	}
	proof := append([]byte(hex.EncodeToString(digest[:])), '\n')
	return file, proof, nil
}

func awaitAssignmentProof(
	ctx context.Context,
	reader *os.File,
	expected []byte,
) error {
	result := make(chan error, 1)
	go func() {
		actual, err := io.ReadAll(io.LimitReader(reader, int64(len(expected)+1)))
		if err == nil && !bytes.Equal(actual, expected) {
			err = errors.New("dataplane assignment acknowledgement mismatch")
		}
		result <- err
	}()
	timer := time.NewTimer(assignmentProofTimeout)
	defer timer.Stop()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		_ = reader.Close()
		return ctx.Err()
	case <-timer.C:
		_ = reader.Close()
		return errors.New("dataplane assignment acknowledgement timed out")
	}
}

func readPublisherProfile(path string) (publisherProfile, error) {
	var p publisherProfile
	data, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	d := yaml.NewDecoder(bytes.NewReader(data))
	d.KnownFields(true)
	if err := d.Decode(&p); err != nil {
		return p, err
	}
	if d.Decode(new(any)) != io.EOF {
		return p, errors.New("expected a single publisher profile")
	}
	return p, nil
}
func runPublisher(ctx context.Context, path, controlplane, controlplaneConfig string, dp []string) error {
	if _, guest := os.LookupEnv(authority.GuestInstanceEnv); guest {
		return errors.New("publisher cannot run in a bootstrap launch")
	}
	p, err := readPublisherProfile(path)
	if err != nil {
		return err
	}
	children := []launch{}
	if dp != nil {
		d, err := readPublisherProfile(dp[0])
		if err != nil {
			return err
		}
		if d.Participants != 2 || len(d.Blocks) > 64 {
			return errors.New("invalid dataplane runtime profile")
		}
		if d.Instance != p.Instance || d.Participants != p.Participants ||
			d.Guards != p.Guards || d.Claims != p.Claims ||
			!slices.Equal(d.Blocks, p.Blocks) {
			return errors.New("dataplane runtime profile does not match publisher profile")
		}
		workers, err := expectedWorkers(d.Guards)
		if err != nil {
			return err
		}
		configData, err := os.ReadFile(dp[2])
		if err != nil {
			return err
		}
		config, err := createSealedFile("yanet-dataplane-config", configData)
		if err != nil {
			return err
		}
		defer config.Close()
		dataplane, err := os.Open(dp[1])
		if err != nil {
			return err
		}
		defer dataplane.Close()
		info, err := dataplane.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return errors.Join(
				errors.New("dataplane executable is not a regular file"),
				err,
			)
		}
		manifest, proof, err := assignmentManifest(
			ctx,
			dataplane,
			config,
			workers,
		)
		if err != nil {
			return err
		}
		defer manifest.Close()
		proofReader, proofWriter, err := os.Pipe()
		if err != nil {
			return err
		}
		defer proofReader.Close()
		defer proofWriter.Close()
		parts := []string{fmt.Sprint(d.Instance), fmt.Sprint(d.Guards), fmt.Sprint(d.Claims)}
		for _, b := range d.Blocks {
			parts = append(parts, fmt.Sprint(b))
		}
		children = append(children, launch{
			Slot:       1,
			Executable: "/proc/self/fd/4",
			Arguments: []string{
				dp[1],
				"--l3b-runtime",
				strings.Join(parts, ","),
				"--config-fd",
				"5",
				"--assignment-manifest-fd",
				"6",
				"--assignment-ack-fd",
				"7",
			},
			Files:           []*os.File{dataplane, config, manifest, proofWriter},
			CloseAfterStart: []*os.File{proofWriter},
			ProofReader:     proofReader,
			Proof:           proof,
		})
		children = append(children, launch{
			Slot:       0,
			Executable: controlplane,
			Arguments: []string{
				controlplane,
				"--require-l3b-publisher",
				"--assignment-manifest-fd",
				"4",
				"-c",
				controlplaneConfig,
			},
			Files: []*os.File{manifest},
		})
	} else {
		children = append(children, launch{
			Slot:       0,
			Executable: controlplane,
			Arguments: []string{
				controlplane,
				"-c",
				controlplaneConfig,
			},
		})
	}
	if int(p.Participants) != len(children) {
		return errors.New("publisher profile does not match launch roster")
	}
	profile, err := authority.NewInstanceProfile(p.Instance, p.Participants, p.Guards, p.Claims, p.Blocks)
	if err != nil {
		return err
	}
	return supervise(ctx, profile, "publisher", 1, children)
}
func run(ctx context.Context, dataplane, dataplaneConfig, controlplane, controlplaneConfig string) (err error) {
	if dataplane == "--publisher" {
		return runPublisher(ctx, dataplaneConfig, controlplane, controlplaneConfig, nil)
	}
	var instanceNumber uint64
	for instanceNumber == 0 {
		var random [8]byte
		if _, err := rand.Read(random[:]); err != nil {
			return err
		}
		instanceNumber = binary.BigEndian.Uint64(random[:])
	}
	profile, err := authority.NewGuestProfile(instanceNumber)
	if err != nil {
		return err
	}
	if err := os.Setenv(authority.GuestInstanceEnv, strconv.FormatUint(instanceNumber, 10)); err != nil {
		return err
	}
	return supervise(ctx, profile, "guest", authority.GuestEpoch, []launch{
		{
			Slot:       authority.GuestDataplaneSlot,
			Executable: dataplane,
			Arguments:  []string{dataplane, "-c", dataplaneConfig},
		},
		{
			Slot:       authority.GuestControlplaneSlot,
			Executable: controlplane,
			Arguments:  []string{controlplane, "-c", controlplaneConfig},
		},
	})
}

type launch struct {
	Slot            int
	Executable      string
	Arguments       []string
	Files           []*os.File
	CloseAfterStart []*os.File
	ProofReader     *os.File
	Proof           []byte
}

func supervise(ctx context.Context, profile *authority.InstanceProfile, mode string, epoch uint64, children []launch) (err error) {
	owner, err := authority.NewInstanceOwner(profile)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, owner.Close()) }()
	type childExit struct {
		Process *os.Process
		State   *os.ProcessState
		Err     error
	}
	started := map[*os.Process]string{}
	var runtimeDP, terminatedDP *os.Process
	exited := make(chan childExit, len(children))
	for _, child := range children {
		process, startError := owner.StartParticipantWithFiles(
			child.Slot,
			child.Executable,
			child.Arguments,
			[3]*os.File{os.Stdin, os.Stdout, os.Stderr},
			child.Files,
		)
		for _, file := range child.CloseAfterStart {
			startError = errors.Join(startError, file.Close())
		}
		if process != nil {
			if mode == "publisher" && child.Slot == 1 {
				runtimeDP = process
			}
			started[process] = child.Executable
			go func() {
				state, err := process.Wait()
				exited <- childExit{process, state, err}
			}()
		}
		if startError != nil {
			err = fmt.Errorf("start %s: %w", child.Executable, startError)
			break
		}
		if child.ProofReader != nil {
			if proofError := awaitAssignmentProof(
				ctx,
				child.ProofReader,
				child.Proof,
			); proofError != nil {
				err = fmt.Errorf(
					"prove %s worker assignments: %w",
					child.Executable,
					proofError,
				)
				break
			}
		}
	}
	if err == nil {
		select {
		case outcome := <-exited:
			err = errors.Join(fmt.Errorf("%s exited: %v", started[outcome.Process], outcome.State), outcome.Err)
			delete(started, outcome.Process)
		case <-ctx.Done():
		}
	}
	if owner.FinishClose(epoch) {
		fmt.Fprintf(os.Stderr, "l3b %s admission drained before child shutdown\n", mode)
	}
	for process := range started {
		if signalError := process.Signal(syscall.SIGTERM); signalError == nil && process == runtimeDP && ctx.Err() != nil {
			terminatedDP = process
		} else if signalError != nil && !errors.Is(signalError, os.ErrProcessDone) {
			err = errors.Join(err, signalError)
		}
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	deadline := timer.C
	for len(started) != 0 {
		select {
		case outcome := <-exited:
			err = errors.Join(err, outcome.Err)
			if outcome.State != nil && !outcome.State.Success() {
				status := outcome.State.Sys().(syscall.WaitStatus)
				if outcome.Process != terminatedDP || !status.Signaled() || status.Signal() != syscall.SIGTERM {
					err = errors.Join(err, fmt.Errorf("%s: %s", started[outcome.Process], outcome.State))
				}
			}
			delete(started, outcome.Process)
		case <-deadline:
			err = errors.Join(err, errors.New("l3b guest shutdown timed out"))
			for process := range started {
				_ = process.Kill()
			}
			deadline = nil
		}
	}
	if proofError := owner.ProveExit(); proofError != nil {
		return errors.Join(err, proofError)
	}
	if owner.FinishClose(epoch) {
		if mode == "publisher" && !owner.SettlePublisherPair(epoch, false) {
			return errors.Join(err, errors.New("l3b publisher receipts unavailable; discard without reuse"))
		}
		return err
	}
	if mode == "publisher" {
		if !owner.FinishFencedClose(epoch) {
			return errors.Join(err, errors.New("private move journal unavailable: fenced close refused; discard without reuse"))
		}
		switch m, state := owner.DiscoverMove(epoch); state {
		case authority.MoveIdle:
			fmt.Fprintln(os.Stderr, "fenced private move journal empty; discard without reuse")
		case authority.MoveUnavailable:
			fmt.Fprintln(os.Stderr, "fenced private move journal unavailable; discard without reuse")
		case authority.MoveFound:
			if owner.RecoverDiscoveredMove(epoch) {
				fmt.Fprintln(os.Stderr, "reconciled fenced private move; admission remains closed")
			}
			fmt.Fprintf(os.Stderr, "fenced private move: journal=%d serial=%d phase=%d front=%d:%d; discard without reuse\n", m.Journal, m.Serial, m.Phase, m.FrontOffset, m.FrontIdentity)
		}
		if owner.SettlePublisherPair(epoch, true) {
			return err
		}
	}
	return errors.Join(err, fmt.Errorf("l3b %s instance did not drain; discard without reuse", mode))
}
