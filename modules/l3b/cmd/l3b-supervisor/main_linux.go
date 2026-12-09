package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "publisher-v2" {
		// The mode is recognised by name only: an incomplete command must not
		// fall through to the v1 route with shifted arguments, and nothing may
		// be created before the v2 path exists.
		if len(os.Args) != 6 {
			fmt.Fprintln(os.Stderr, "usage: l3b-supervisor publisher-v2 DATAPLANE DATAPLANE_CONFIG CONTROLPLANE CONTROLPLANE_CONFIG")
			os.Exit(2)
		}
		// The composition below is prepared and tested, but the mode is not open:
		// the v2 gateway service is registered by the director, the publish path is
		// not wired, and a cohort started here would own a backing nothing can
		// serve. The refusal is explicit so the mode never falls through to v1.
		fmt.Fprintln(os.Stderr, "l3b-supervisor: publisher-v2 is prepared but not enabled: "+
			"the v2 service registration and the publish path are still missing")
		os.Exit(1)
	}
	if len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "usage: l3b-supervisor DATAPLANE DATAPLANE_CONFIG CONTROLPLANE CONTROLPLANE_CONFIG")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx, os.Args[1], os.Args[2], os.Args[3], os.Args[4]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, dataplane, dataplaneConfig, controlplane, controlplaneConfig string) (err error) {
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
	owner, err := authority.NewInstanceOwner(profile)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, owner.Close()) }()
	if err := os.Setenv(authority.GuestInstanceEnv, strconv.FormatUint(instanceNumber, 10)); err != nil {
		return err
	}
	type childExit struct {
		Process *os.Process
		State   *os.ProcessState
		Err     error
	}
	started := map[*os.Process]string{}
	exited := make(chan childExit, 2)
	for _, child := range []struct {
		Slot          int
		Executable    string
		Configuration string
	}{
		{authority.GuestDataplaneSlot, dataplane, dataplaneConfig},
		{authority.GuestControlplaneSlot, controlplane, controlplaneConfig},
	} {
		process, startError := owner.StartParticipant(child.Slot, child.Executable,
			[]string{child.Executable, "-c", child.Configuration},
			[3]*os.File{os.Stdin, os.Stdout, os.Stderr},
		)
		if process != nil {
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
	}
	if err == nil {
		select {
		case outcome := <-exited:
			err = errors.Join(fmt.Errorf("%s exited: %v", started[outcome.Process], outcome.State), outcome.Err)
			delete(started, outcome.Process)
		case <-ctx.Done():
		}
	}
	if owner.FinishClose(authority.GuestEpoch) {
		fmt.Fprintln(os.Stderr, "l3b guest admission drained before child shutdown")
	}
	for process := range started {
		if signalError := process.Signal(syscall.SIGTERM); signalError != nil && !errors.Is(signalError, os.ErrProcessDone) {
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
			// A child ended by the stop signal it was sent left as designed.

			// The v1 dataplane has no stop handler and is stopped from outside, so
			// its death by that signal is the stop, not a failure.
			if state := outcome.State; state != nil && !state.Success() && !endedByStopSignal(state) {
				err = errors.Join(err, fmt.Errorf("%s: %s", started[outcome.Process], state))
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
	if !owner.FinishClose(authority.GuestEpoch) {
		return errors.Join(err, errors.New("l3b guest instance did not drain; discard without reuse"))
	}
	return err
}

// endedByStopSignal reports whether a child was ended by SIGTERM, the signal
// the supervisor sends on stop.
func endedByStopSignal(state *os.ProcessState) bool {
	status, ok := state.Sys().(syscall.WaitStatus)
	return ok && status.Signaled() && status.Signal() == syscall.SIGTERM
}
