package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// publisherV2StopTimeout bounds one ordered stop step. Reaching it is a failure
// of this launch, not a shutdown: the run is reported with the error and no drain
// is claimed. The deadline signal is never reported as an orderly stop.
const publisherV2StopTimeout = 5 * time.Second

// publisherV2ExitError turns one child's exit into an error unless that child was
// asked to stop and left with status zero.
//
// The status is kept: a non-zero control-plane exit is a failure even when the
// process left without a wait error, and an exit before the stop was requested is
// an early exit, not a shutdown.
func publisherV2ExitError(name string, code int, waitErr error, asked bool) error {
	if waitErr != nil {
		return fmt.Errorf("%s wait: %w", name, waitErr)
	}
	if code == 0 && asked {
		return nil
	}
	if !asked {
		return fmt.Errorf("%s exited before shutdown with status %d", name, code)
	}

	return fmt.Errorf("%s exited with status %d", name, code)
}

// publisherV2Participant is one child of the cohort.
//
// The three flags are distinct facts, not one "started": `HandedOff` means this
// supervisor successfully handed the backing descriptor to the child, `Running`
// means an exit was not collected yet, and `Asked` means the stop request was
// delivered. Only a delivered request can turn a zero status into a normal stop.
type publisherV2Participant struct {
	Slot          int
	Name          string
	Executable    string
	Configuration string
	// Arguments are passed after the executable, and Extra are inherited after
	// the backing channel on descriptors 4, 5, ...: the numbers the arguments
	// name are the positions of the files here.
	Arguments []string
	Extra     []*os.File
	Process   *os.Process
	HandedOff bool
	Running   bool
	Asked     bool
}

// publisherV2Exit is one observed child exit.
type publisherV2Exit struct {
	Name    string
	Code    int
	WaitErr error
}

// sealedDescriptor copies a payload into a write-sealed memfd.
//
// Sealing is what makes the descriptor an input the child cannot change: the
// supervisor writes the bytes once, seals growth, shrinkage and writes, and every
// reader afterwards sees the same bytes.
func sealedDescriptor(name string, payload []byte) (*os.File, error) {
	fd, err := unix.MemfdCreate(name, unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", name, err)
	}
	file := os.NewFile(uintptr(fd), name)
	fail := func(err error) (*os.File, error) {
		_ = file.Close()

		return nil, err
	}
	if _, err := file.Write(payload); err != nil {
		return fail(fmt.Errorf("write %s: %w", name, err))
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fail(fmt.Errorf("rewind %s: %w", name, err))
	}
	seals := unix.F_SEAL_WRITE | unix.F_SEAL_GROW | unix.F_SEAL_SHRINK |
		unix.F_SEAL_SEAL
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, seals); err != nil {
		return fail(fmt.Errorf("seal %s: %w", name, err))
	}

	return file, nil
}

// openSealedDescription returns a read-only description of the same sealed object
// with its own file offset.
//
// A descriptor handed to a child shares the open file description, and therefore
// the offset, so two sequential readers of one descriptor would see the second
// read start where the first ended. Each child gets its own description instead,
// and none of them can write: the object is sealed, and every handoff is opened
// read-only.
func openSealedDescription(file *os.File) (*os.File, error) {
	if file == nil {
		return nil, errors.New("sealed input is missing")
	}
	description, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", file.Fd()))
	if err != nil {
		return nil, fmt.Errorf("reopen sealed input: %w", err)
	}

	return description, nil
}

// sealedConfigSnapshot copies the dataplane configuration into a sealed memfd.
//
// The launched dataplane never reopens the original path: it parses exactly the
// bytes the supervisor read and sealed.
func sealedConfigSnapshot(path string) (*os.File, error) {
	payload, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read dataplane config %s: %w", path, err)
	}

	return sealedDescriptor("l3b-config-snapshot", payload)
}

// readManifestPrefix runs the dataplane in descriptor-only mode against the
// sealed snapshot.
//
// The child runs the ordinary parser and the sole encoder and writes the manifest
// prefix; it never attaches authority, opens an epoch or starts EAL. The snapshot
// is its descriptor 3.
func readManifestPrefix(executable string, snapshot *os.File) ([]byte, error) {
	command := exec.Command(executable, "--manifest", "--config-fd", "3")
	command.ExtraFiles = []*os.File{snapshot}
	output, err := command.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("dataplane manifest pipe: %w", err)
	}
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("dataplane manifest of the sealed config: %w", err)
	}
	// The answer is bounded by its own format: a fixed prefix, then exactly the
	// remainder the declared total names, then end of stream. Nothing is read to
	// an unbounded limit.
	// A refusal stops reading, so the read end is closed before waiting: a child
	// that is still writing would otherwise block on a full pipe while this
	// supervisor blocks on its exit. The successful path is different: it reads
	// to end of stream and only then waits.
	fail := func(err error) ([]byte, error) {
		_ = output.Close()
		_ = command.Wait()

		return nil, err
	}
	header := make([]byte, authority.WorkerManifestPrefixBytes)
	if _, err := io.ReadFull(output, header); err != nil {
		return fail(fmt.Errorf("dataplane manifest prefix: %w", err))
	}
	if string(header[:len(authority.WorkerAssignmentTag)]) != authority.WorkerAssignmentTag {
		return fail(errors.New("dataplane manifest does not carry the assignment tag"))
	}
	total := int64(binary.BigEndian.Uint32(header[8:12]))
	if total <= int64(authority.WorkerManifestPrefixBytes+
		authority.WorkerManifestTrailerBytes) ||
		total > authority.WorkerManifestMaxBytes {
		return fail(fmt.Errorf(
			"dataplane manifest declares %d bytes, which is not a prefix this process accepts",
			total,
		))
	}
	prefix := make([]byte, total-authority.WorkerManifestTrailerBytes)
	copy(prefix, header)
	if _, err := io.ReadFull(output, prefix[len(header):]); err != nil {
		return fail(fmt.Errorf("dataplane manifest: %w", err))
	}
	extra := make([]byte, 1)
	if written, err := output.Read(extra); written != 0 || err != io.EOF {
		return fail(errors.New("dataplane manifest has trailing bytes"))
	}
	if err := command.Wait(); err != nil {
		return nil, fmt.Errorf("dataplane manifest of the sealed config: %w", err)
	}

	return prefix, nil
}

// awaitAssignmentAck reads the one acknowledgement line the dataplane writes
// after proving its own rows match the sealed manifest.
//
// The deadline is the same bound as one stop step: a child that does not
// acknowledge does not become part of the cohort.
func awaitAssignmentAck(reader *os.File, digest []byte) error {
	if err := reader.SetReadDeadline(time.Now().Add(publisherV2StopTimeout)); err != nil {
		return fmt.Errorf("assignment acknowledgement deadline: %w", err)
	}
	// The line has one fixed length, so it is read as exactly that many bytes: a
	// growing buffer would accept an arbitrary amount before a newline.
	line := make([]byte, len(authority.FormatWorkerAssignmentAck(digest)))
	if _, err := io.ReadFull(reader, line); err != nil {
		return fmt.Errorf("assignment acknowledgement: %w", err)
	}
	if err := authority.ParseWorkerAssignmentAck(string(line), digest); err != nil {
		return err
	}
	extra := make([]byte, 1)
	if written, err := reader.Read(extra); written != 0 || err != io.EOF {
		return errors.New("assignment acknowledgement has trailing bytes")
	}

	return nil
}

// runPublisherV2 starts the standard v2 cohort this process owns.// runPublisherV2 starts the standard v2 cohort this process owns.
//
// The launch envelope is the exact 14/14 profile and the epoch, and it comes
// from the environment of this supervisor. The supervisor creates the fresh
// backing from that profile and hands its descriptor to both children: the
// dataplane enters its roster slot, and the control plane rebuilds the same
// profile, verifies it against its own configured assignment, binds block 12 to
// its own participant assignment and admits the domain.
//
// The envelope must name the epoch a fresh owner opens. Another epoch names an
// instance this path cannot create, and that is refused before a backing exists.
//
// Shutdown is ordered by the control plane itself: it closes its own admission
// before releasing the slot, and only then does this supervisor prove the exits
// and close the epoch. A failure does not reopen this backing.
func runPublisherV2(ctx context.Context, dataplane, dataplaneConfig, controlplane, controlplaneConfig string) (err error) {
	launch, requested, err := authority.LoadPublisherV2Launch()
	if err != nil {
		return err
	}
	if !requested {
		return errors.New("publisher_v2 launch is not enabled: no launch envelope")
	}
	if err := launch.ValidateFresh(); err != nil {
		return err
	}
	// The protected composition comes from the sealed config: the dataplane
	// encodes the prefix, this supervisor validates it and appends the only
	// authoritative digest. The envelope's number is an expectation compared
	// against that manifest, not its source.
	snapshot, err := sealedConfigSnapshot(dataplaneConfig)
	if err != nil {
		return err
	}
	defer snapshot.Close()
	// The preflight child gets its own read-only description: a descriptor
	// handed to a child shares the offset with every other holder, so the
	// launched dataplane must not inherit the position the preflight left.
	preflightSnapshot, err := openSealedDescription(snapshot)
	if err != nil {
		return err
	}
	defer preflightSnapshot.Close()
	prefix, err := readManifestPrefix(dataplane, preflightSnapshot)
	if err != nil {
		return err
	}
	// The launched dataplane reads the same sealed bytes, also read-only and also
	// from its own offset.
	dataplaneSnapshot, err := openSealedDescription(snapshot)
	if err != nil {
		return err
	}
	defer dataplaneSnapshot.Close()
	// The sealing step parses the prefix once and answers with that record and the
	// digest, so the same bytes are neither parsed nor hashed a second time.
	sealed, err := authority.SealWorkerAssignmentManifest(prefix)
	if err != nil {
		return err
	}
	if uint32(len(sealed.Parsed.Workers)) != launch.Workers {
		return fmt.Errorf(
			"publisher_v2 launch names %d workers, the sealed manifest declares %d",
			launch.Workers, len(sealed.Parsed.Workers),
		)
	}
	digest := sealed.Digest
	manifestFile, err := sealedDescriptor("l3b-assignment-manifest", sealed.Bytes)
	if err != nil {
		return err
	}
	defer manifestFile.Close()
	// Each consumer of the sealed manifest gets a read-only description of its
	// own, so every read starts at the beginning and none of them can write.
	dataplaneManifest, err := openSealedDescription(manifestFile)
	if err != nil {
		return err
	}
	defer dataplaneManifest.Close()
	controlplaneManifest, err := openSealedDescription(manifestFile)
	if err != nil {
		return err
	}
	defer controlplaneManifest.Close()
	ackRead, ackWrite, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("assignment acknowledgement pipe: %w", err)
	}
	// The write end belongs to the child only once the handoff succeeded. A
	// refusal before that closes it here, so a later failure cannot be mistaken
	// for a child that is still acknowledging.
	ackHandedOff := false
	defer func() {
		_ = ackRead.Close()
		if !ackHandedOff {
			_ = ackWrite.Close()
		}
	}()
	// The expectations above are checks; the working profile is a separate value
	// sized from the number the manifest proved.
	working := launch
	working.Workers = uint32(len(sealed.Parsed.Workers))
	profile, err := working.Profile()
	if err != nil {
		return err
	}
	owner, err := authority.NewInstanceOwner(profile)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, owner.Close()) }()

	children := []*publisherV2Participant{
		{
			Slot: authority.PublisherV2DataplaneSlot, Name: "dataplane",
			Executable: dataplane, Configuration: dataplaneConfig,
			Arguments: []string{
				"--config-fd", "4",
				"--assignment-manifest-fd", "5",
				"--assignment-ack-fd", "6",
			},
			Extra: []*os.File{dataplaneSnapshot, dataplaneManifest, ackWrite},
		},
		{
			Slot: authority.PublisherV2ControlplaneSlot, Name: "controlplane",
			Executable: controlplane, Configuration: controlplaneConfig,
			// The control plane receives the same read-only manifest on its
			// descriptor 4 after the dataplane proved it. Its entry point is a
			// frozen surface and takes no new flag, so the descriptor number is
			// the contract.
			Arguments: []string{"-c", controlplaneConfig},
			Extra:     []*os.File{controlplaneManifest},
		},
	}
	exited := make(chan publisherV2Exit, len(children))
	byName := make(map[string]*publisherV2Participant, len(children))
	pending := 0
	start := func(target *publisherV2Participant) error {
		arguments := append([]string{target.Executable}, target.Arguments...)
		process, startError := owner.StartParticipantWithFiles(target.Slot, target.Executable,
			arguments,
			[3]*os.File{os.Stdin, os.Stdout, os.Stderr},
			target.Extra,
		)
		if startError == nil && target.Name == "dataplane" {
			// The writer end belongs to the child; closing ours is what lets the
			// supervisor see the acknowledgement as a line rather than a held
			// pipe.
			ackHandedOff = true
			_ = ackWrite.Close()
		}
		if process != nil {
			target.Process = process
			target.Running = true
			pending++
			go func(name string, process *os.Process) {
				state, waitError := process.Wait()
				code := -1
				if state != nil {
					code = state.ExitCode()
				}
				exited <- publisherV2Exit{Name: name, Code: code, WaitErr: waitError}
			}(target.Name, process)
		}
		if startError != nil {
			// A returned process is still reaped above, but the descriptor was
			// not handed to it: this slot is not part of the cohort.
			return fmt.Errorf("start %s: %w", target.Name, startError)
		}
		target.HandedOff = true
		return nil
	}
	for _, target := range children {
		byName[target.Name] = target
	}
	// The reader joins first and its slot has to be enrolled before the writer
	// exists: the control plane admits its domain only for a complete cohort.
	// The writer's own enrollment is the readiness this supervisor can observe;
	// its admission is its own contract and is not guessed from the process.
	if err = start(children[0]); err == nil {
		// The dataplane acknowledges the sealed digest after proving its own
		// rows match it, and before it claims the roster. The control plane is
		// not launched until that identity is verified.
		err = awaitAssignmentAck(ackRead, digest)
	}
	if err == nil {
		err = owner.WaitEnrolled(
			authority.PublisherV2DataplaneSlot, launch.Epoch,
			authority.CohortReadinessTimeout,
		)
	}
	if err == nil {
		// Enrollment is registration; the worker path has to report itself
		// started before the writer exists.
		err = owner.WaitReady(
			authority.PublisherV2DataplaneSlot, launch.Epoch,
			authority.CohortReadinessTimeout,
		)
	}
	if err == nil {
		// A cancelled start does not become a cohort: the writer is not launched
		// after the cancellation was observed at this step. This is not a general
		// cancellation of the stages: a read already in progress ends on its own
		// bound (the acknowledgement deadline), not on this check.
		err = ctx.Err()
	}
	if err == nil {
		err = start(children[1])
	}
	if err == nil {
		err = owner.WaitEnrolled(
			authority.PublisherV2ControlplaneSlot, launch.Epoch,
			authority.CohortReadinessTimeout,
		)
	}
	// Only successfully handed-off descriptors form the cohort: a process that
	// was returned by a failed handoff is reaped but its slot was never started.
	startedAll := children[0].HandedOff && children[1].HandedOff

	// Wait for the context or for a child leaving on its own. An early exit is a
	// failure even when its status is zero: the cohort was supposed to run. An
	// already delivered exit wins over a simultaneous cancellation, so a child
	// that left before the stop is not reported as a normal shutdown.
	record := func(outcome publisherV2Exit) {
		pending--
		byName[outcome.Name].Running = false
		err = errors.Join(err, publisherV2ExitError(
			outcome.Name, outcome.Code, outcome.WaitErr, byName[outcome.Name].Asked,
		))
	}
	if pending != 0 && err == nil {
		select {
		case outcome := <-exited:
			record(outcome)
		default:
			select {
			case outcome := <-exited:
				record(outcome)
			case <-ctx.Done():
				// The cancellation and the exit may be ready together; an exit
				// that is already there wins, so it is not mistaken for a stop.
				select {
				case outcome := <-exited:
					record(outcome)
				default:
				}
			}
		}
	}
	deadline := time.NewTimer(publisherV2StopTimeout)
	defer deadline.Stop()
	timeout := deadline.C
	stopUnproven := false
	// Stop the writer before the reader: the control plane closes its own
	// admission and leaves its slot, and only then does the dataplane stop.
	// Signalling both at once would leave the order of those steps unproven.
	stop := func(target *publisherV2Participant) {
		if !target.Running {
			return
		}
		// The request is recorded only once it was delivered: a process that is
		// already gone is an early exit, not a shutdown.
		if signalError := target.Process.Signal(syscall.SIGTERM); signalError != nil {
			if !errors.Is(signalError, os.ErrProcessDone) {
				err = errors.Join(err, fmt.Errorf("stop %s: %w", target.Name, signalError))
			}
		} else {
			target.Asked = true
		}
		for target.Running && pending != 0 && timeout != nil {
			select {
			case outcome := <-exited:
				pending--
				byName[outcome.Name].Running = false
				err = errors.Join(err, publisherV2ExitError(
					outcome.Name, outcome.Code, outcome.WaitErr, byName[outcome.Name].Asked,
				))
			case <-timeout:
				// The deadline is a failed launch, not a shutdown. The MVP stop
				// path does not send SIGKILL: the run is reported as unproven and
				// no drain is claimed. What remains is left to the caller's
				// failure handling, not presented as an orderly stop.
				stopUnproven = true
				err = errors.Join(err, fmt.Errorf(
					"l3b publisher_v2 stop is unproven: %s is still running",
					target.Name,
				))
				timeout = nil
			}
		}
	}
	stop(children[1])
	// The dataplane is signalled only after the writer proved an orderly close.
	// A writer that existed has to leave three facts behind, not just a status:
	// the request was delivered, the process is gone without an error, and the
	// shared mapping shows a closed admission word with the control-plane slot
	// released. A zero exit alone does not prove the word, the release or the
	// drop, so it is not taken for a close and the dependent step does not run.
	//
	// A launch that failed before the writer existed has no word to prove: the
	// control plane is not running and was never registered, so the dataplane is
	// stopped without that proof and the recorded start error is the result. No
	// drain is claimed in that case either.
	if children[1].HandedOff {
		if stopUnproven || err != nil || children[1].Running {
			return err
		}
		if !owner.WriterAdmissionClosed(profile, launch.Epoch) {
			return errors.Join(err, errors.New(
				"l3b publisher_v2 control plane left no proved close: "+
					"admission word or enrollment is not released",
			))
		}
		// A closed word is not yet the drop: every operation the writer
		// appended has to have settled as a CP drop, otherwise the stop left
		// an operation the dataplane must not inherit.
		if !owner.JournalCPDropped(profile, launch.Receipts, launch.Epoch) {
			return errors.Join(err, errors.New(
				"l3b publisher_v2 control plane left an unsettled journal: "+
					"the drop is not proved",
			))
		}
	} else if stopUnproven {
		return err
	}
	stop(children[0])
	if !startedAll || stopUnproven {
		// ProveExit would fail on a slot that never started or did not leave, and
		// this launch does not claim a drain it cannot prove.
		return err
	}
	if proofError := owner.ProveExit(); proofError != nil {
		return errors.Join(err, proofError)
	}
	// The dataplane records its stop after its workers were joined. A process
	// that vanished without that word is not a normal stop, even when it exited
	// with status zero, so the drain is not claimed.
	if !owner.ParticipantStopped(authority.PublisherV2DataplaneSlot, launch.Epoch) {
		return errors.Join(err, errors.New(
			"l3b publisher_v2 dataplane did not record its stop; drain unproved",
		))
	}
	if err != nil {
		return err
	}
	// FinishClose closes the epoch of this owner; it is not the terminal drain of
	// the dataplane. The drain is proved by the dataplane participant, and this
	// supervisor does not claim it here.
	if !owner.FinishClose(launch.Epoch) {
		return errors.New("l3b publisher_v2 instance did not close; discard without reuse")
	}

	return nil
}
