// Command l3b-supervisor starts a native L3B pair in the isolated lab.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) != 5 || args[0] != "publisher-v2" {
		return fmt.Errorf("usage: l3b-supervisor publisher-v2 DATAPLANE DATAPLANE_CONFIG CONTROLPLANE CONTROLPLANE_CONFIG")
	}
	// shortcut: the isolated guest has one instance and creates a fresh kni0.
	if _, err := net.InterfaceByName("kni0"); err == nil {
		return fmt.Errorf("guest interface already present")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	descriptor := -1
	dataplane := exec.CommandContext(ctx, args[1], args[2])
	dataplane.Stdout, dataplane.Stderr = os.Stdout, os.Stderr
	dataplane.SysProcAttr = &syscall.SysProcAttr{PidFD: &descriptor}
	if err := dataplane.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- dataplane.Wait(); close(exited) }()
	defer func() { cancel(); <-exited }()
	if descriptor < 0 {
		return fmt.Errorf("dataplane pidfd unavailable")
	}
	process := os.NewFile(uintptr(descriptor), "dataplane")
	defer process.Close()
	deadline := time.NewTimer(45 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-exited:
			return fmt.Errorf("dataplane exited before readiness: %v", err)
		case <-deadline.C:
			return fmt.Errorf("dataplane readiness timed out")
		case <-ticker.C:
		}
		if _, err := net.InterfaceByName("kni0"); err != nil {
			continue
		}
		storage, err := zone.Attach("/dev/hugepages/yanet")
		if err != nil {
			continue
		}
		ready := len(storage.Instances) == 1 && storage.Instances[0].Dp.WorkerCount > 0
		if err := storage.Close(); err != nil {
			return err
		}
		if ready {
			break
		}
	}
	fmt.Println("l3b-supervisor: dataplane ready")
	control := exec.CommandContext(ctx, args[3], "-c", args[4])
	control.Stdout, control.Stderr = os.Stdout, os.Stderr
	control.ExtraFiles = []*os.File{process}
	control.Env = append(os.Environ(), "YANET_L3B_DATAPLANE_PIDFD=3")
	if err := control.Start(); err != nil {
		return err
	}
	fmt.Println("l3b-supervisor: control plane started")
	stopped := make(chan error, 1)
	go func() { stopped <- control.Wait() }()
	select {
	case err := <-exited:
		fmt.Printf("l3b-supervisor: dataplane exited: %v\n", err)
		// Keep the gateway reachable to report the stopped dataplane.
		return <-stopped
	case err := <-stopped:
		return err
	}
}
