package replay_test

import (
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/c2h5oh/datasize"
)

// The flags name what the replay tool reproduces and sends through it.
// They stay at their defaults under the test run of the tree.
var (
	flagSnapshot = flag.String("snapshot", "", "snapshot directory to reproduce")
	flagPcap     = flag.String("pcap", "", "capture of Ethernet frames to send through the dataplane")
	flagIngress  = flag.String("ingress", "auto",
		"port the packets enter on: a device name, or auto for the port the captured workers poll")
	flagLimit = flag.Int("limit", 0, "send only the first N packets of the capture; 0 sends all")
	flagBurst = flag.Int("burst", 32,
		"most packets of one port, within a millisecond of the capture, in one pipeline round of the sequential pass")
	flagPerPacket = flag.Bool("per-packet", false,
		"run one packet per round and write a verdict per packet")
	flagOut   = flag.String("out", "", "directory the verdict and counter files go to; unset takes the directory of the capture")
	flagServe = flag.String("serve", "",
		"also serve the gateway of the replay on this address, for the regular clients, until interrupted")
	flagDevices = flag.String("devices", "",
		"comma separated ports of the topology, added to the ports of the snapshot")
	flagModules = flag.String("modules", "acl,forward,route",
		"comma separated module types to load when no snapshot names them")
	flagAdapters = flag.String("adapters", "plain",
		"comma separated device types to load when no snapshot names them: plain, vlan, vxlan, trafgen")
	flagCPMemory = flag.String("cp-memory", "",
		"control plane zone of the harness, such as 8GB; unset takes the size the capture implies")
	flagReset = flag.String("reset", "auto",
		"restore packet payloads between benchmark rounds: auto, none or payload; a moved header boundary is restored either way")
	flagVerify = flag.Bool("verify", false,
		"read every replayed config back and compare it with the snapshot")
	flagBatch   = flag.Int("batch", 32, "packets of one pipeline round in the benchmark")
	flagWindows = flag.Int("windows", 64, "stretches of the capture the benchmark measures")
	flagVerbose = flag.Bool("v", false, "log the gateway and the replay")
)

// replayOptions is what a run of the tool does.
type replayOptions struct {
	// Snapshot is the directory of the configuration to reproduce.
	Snapshot string
	// Pcap is the capture to send through the dataplane.
	Pcap string
	// Ingress is the port the packets enter on, or auto.
	Ingress string
	// Limit caps the packets of the capture; 0 sends all.
	Limit int
	// Burst is the most packets of one port in one pipeline round of the
	// sequential pass; a round covers a millisecond of the capture at most.
	Burst int
	// PerPacket runs one packet per round and writes a verdict per packet.
	PerPacket bool
	// Out is the directory the verdict and counter files go to: the one
	// given, else the directory of the capture.
	Out string
	// Serve has the gateway serve this address too, until interrupted.
	Serve string
	// Devices, Modules and Adapters are comma separated types of the
	// dataplane when no snapshot names them.
	Devices  string
	Modules  string
	Adapters string
	// CPMemory caps the control plane zone of the harness; 0 takes what
	// the capture implies.
	CPMemory uint64
	// Reset is auto, none or payload.
	Reset string
	// Verify reads every replayed config back and compares it.
	Verify bool
	// Batch is the packets of one pipeline round in the benchmark.
	Batch int
	// Windows is the stretches of the capture the benchmark measures.
	Windows int
	// Verbose logs the gateway and the replay.
	Verbose bool
}

// parseOptions reads the options off the flags and refuses a combination
// the replay cannot run.
func parseOptions() (replayOptions, error) {
	options := replayOptions{
		Snapshot:  *flagSnapshot,
		Pcap:      *flagPcap,
		Ingress:   *flagIngress,
		Limit:     *flagLimit,
		Burst:     *flagBurst,
		PerPacket: *flagPerPacket,
		Out:       *flagOut,
		Serve:     *flagServe,
		Devices:   *flagDevices,
		Modules:   *flagModules,
		Adapters:  *flagAdapters,
		Reset:     *flagReset,
		Verify:    *flagVerify,
		Batch:     *flagBatch,
		Windows:   *flagWindows,
		Verbose:   *flagVerbose,
	}
	if *flagCPMemory != "" {
		var size datasize.ByteSize
		if err := size.UnmarshalText([]byte(*flagCPMemory)); err != nil {
			return options, fmt.Errorf("-cp-memory %s: %w", *flagCPMemory, err)
		}
		options.CPMemory = uint64(size)
	}
	if options.Out == "" {
		options.Out = filepath.Dir(options.Pcap)
	}
	if options.Burst < 1 || options.Batch < 1 || options.Windows < 1 {
		return options, errors.New("-burst, -batch and -windows take a positive number")
	}
	if !slices.Contains([]string{"auto", "none", "payload"}, options.Reset) {
		return options, errors.New("-reset takes auto, none or payload")
	}
	return options, nil
}
