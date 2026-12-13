package replay_test

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"testing"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
)

// resetMode is what the benchmark puts back into a packet between two
// rounds; the name of a mode is the row the benchmark prints it under.
type resetMode int

const (
	// resetNothing leaves a packet as the pipeline left it.
	resetNothing resetMode = iota
	// resetPayload restores the bytes of the frame.
	resetPayload
	// resetGeometry also puts the header boundary of the first segment
	// back, which a tag or an encapsulation moves.
	resetGeometry
)

// String names what a mode restores; "nothing" when it restores nothing.
func (m resetMode) String() string {
	switch m {
	case resetPayload:
		return "payload"
	case resetGeometry:
		return "payload+geometry"
	}
	return "nothing"
}

// Benchmark_Replay_Windows measures the pipeline round of the replayed
// configuration over windows of a capture, one row per window.
//
// A window is a stretch of consecutive packets, so a measurement sees the
// mix of flows, packet sizes and devices a worker saw at that moment, and
// the windows spread evenly over the capture. The harness times its own
// loop alone: building the packets, and all this tool does around it,
// stays out of the number.
//
// A packet the pipeline leaves changed has to be put back before the next
// round, and that reset is part of the measured loop, so two measurements
// compare only under the same reset. The payload reset comes from the
// configuration, since whether a module rewrites a packet is read off the
// functions it runs; the geometry reset is found by two probe rounds of
// every window, which fail the moment a packet ends a round with its
// header boundary moved. The row is named after the reset, so runs under
// different resets are never laid side by side.
//
// The standard output holds the rows alone and the report of the replay
// goes to the error output, so the rows can be saved for a comparison.
// The setup, the dataplane and its configuration and the frames of every
// window, runs once per run of the benchmark: a row is timed from where
// its own loop starts, so no row holds the setup.
func Benchmark_Replay_Windows(b *testing.B) {
	options, err := parseOptions()
	if err != nil {
		b.Fatal(err)
	}
	if options.Snapshot == "" || options.Pcap == "" {
		b.Skip("a benchmark needs -snapshot and -pcap")
	}
	report := os.Stderr
	replayed, snapshot := reproduce(b, options, report)
	silenceGenerators(b, snapshot, replayed.Connection(), report)

	captured := readReplayCapture(b, replayed, snapshot, options)
	if len(captured.Skipped) > 0 {
		fmt.Fprintf(report, "%d packets of the capture are longer than a packet holds and are left out\n",
			len(captured.Skipped))
	}
	fmt.Fprintf(report, "ingress: %s; %d packets enter\n", captured.Choice, len(captured.Frames))
	frames, refused := buildable(replayed.dataplane, captured.Frames)
	if refused > 0 {
		fmt.Fprintf(report, "%d packets the parser refuses are left out\n", refused)
	}
	windows := benchWindows(frames, options.Batch, options.Windows)
	if len(windows) == 0 {
		b.Fatal("the capture is shorter than one batch")
	}

	wanted := resetNothing
	if options.Reset == "payload" || (options.Reset == "auto" && needsPayloadReset(snapshot.Instance)) {
		wanted = resetPayload
	}
	reset, err := neededReset(replayed.dataplane, windows, wanted)
	if err != nil {
		b.Fatal(err)
	}
	fmt.Fprintf(report, "%d windows of up to %d packets, %s restored between rounds\n",
		len(windows), options.Batch, reset)

	for _, window := range windows {
		b.Run(fmt.Sprintf("%s/window=%d", reset, window.Start), func(b *testing.B) {
			replayed.dataplane.Bench(b, window.Packets(), window.Config(reset))
		})
	}
}

// benchWindow is one stretch of the capture, built for the harness.
type benchWindow struct {
	// Start is the index of the first packet of the window among the
	// frames the parser takes.
	Start  int
	Frames []frame
}

// Packets are the frames of the window as the harness builds them from.
func (m benchWindow) Packets() []gopacket.Packet {
	packets := make([]gopacket.Packet, len(m.Frames))
	for idx := range m.Frames {
		packets[idx] = gopacket.NewPacket(m.Frames[idx].Data, layers.LayerTypeEthernet, gopacket.Default)
	}
	return packets
}

// Config is how the harness runs the rounds of the window: every frame
// enters on its port, under the reset given.
func (m benchWindow) Config(reset resetMode) nativetest.BenchConfig {
	config := nativetest.BenchConfig{
		DeviceIDs:     make([]uint16, len(m.Frames)),
		ResetPayload:  reset != resetNothing,
		ResetGeometry: reset == resetGeometry,
	}
	for idx := range m.Frames {
		config.DeviceIDs[idx] = m.Frames[idx].DeviceID
	}
	return config
}

// buildable leaves out the frames the parser of the dataplane refuses and
// counts them.
//
// The benchmark builds its packets before the first round and a frame
// that does not build fails the whole list, so it takes the frames that
// run, as the sequential replay does.
func buildable(dataplane *nativetest.Dataplane, frames []frame) ([]frame, int) {
	verdicts := accepted(dataplane, frames)
	kept := make([]frame, 0, len(frames))
	for idx, takes := range verdicts {
		if takes {
			kept = append(kept, frames[idx])
		}
	}
	return kept, len(frames) - len(kept)
}

// accepted asks the parser of the dataplane whether it takes each frame.
//
// A frame the builder refuses, such as one longer than a packet holds,
// fails the whole list; the frames are then asked one at a time.
func accepted(dataplane *nativetest.Dataplane, frames []frame) []bool {
	data := make([][]byte, len(frames))
	for idx := range frames {
		data[idx] = frames[idx].Data
	}
	verdicts, err := dataplane.ParseFrames(data...)
	if err == nil {
		return verdicts
	}
	verdicts = make([]bool, len(frames))
	for idx := range frames {
		one, err := dataplane.ParseFrames(frames[idx].Data)
		verdicts[idx] = err == nil && len(one) > 0 && one[0]
	}
	return verdicts
}

// benchWindows builds the stretches of the capture the benchmark measures.
func benchWindows(frames []frame, batch, count int) []benchWindow {
	windows := make([]benchWindow, 0, count)
	for _, start := range windowStarts(len(frames), batch, count) {
		windows = append(windows, benchWindow{Start: start, Frames: frames[start : start+batch]})
	}
	return windows
}

// neededReset is the reset the rounds of the windows need: the one asked
// for, or the one that also restores the header boundary when a pipeline
// moves it.
//
// Two probe rounds of every window tell whether a reset recycles every
// packet. The harness notices only a moved boundary, so a failed probe is
// answered by the full reset alone.
func neededReset(
	dataplane *nativetest.Dataplane,
	windows []benchWindow,
	wanted resetMode,
) (resetMode, error) {
	if recyclable(dataplane, windows, wanted) {
		return wanted, nil
	}
	if recyclable(dataplane, windows, resetGeometry) {
		return resetGeometry, nil
	}
	return resetGeometry, errors.New(
		"the pipeline changes the packets of the capture in a way no reset undoes between rounds",
	)
}

// recyclable reports whether every window runs two rounds under a reset,
// which is the first round that finds a packet the reset did not put back.
func recyclable(dataplane *nativetest.Dataplane, windows []benchWindow, reset resetMode) bool {
	for _, window := range windows {
		data := make([][]byte, len(window.Frames))
		for idx := range window.Frames {
			data[idx] = window.Frames[idx].Data
		}
		if _, err := dataplane.MeasureRounds(2, data, window.Config(reset)); err != nil {
			return false
		}
	}
	return true
}

// windowStarts spreads count windows of batch packets evenly over a
// capture of total packets, without repetition.
func windowStarts(total, batch, count int) []int {
	if batch <= 0 || total < batch || count <= 0 {
		return nil
	}
	last := total - batch
	count = min(count, last+1)
	starts := make([]int, 0, count)
	for idx := 0; idx < count; idx++ {
		if count == 1 {
			starts = append(starts, 0)
			continue
		}
		start := idx * last / (count - 1)
		if !slices.Contains(starts, start) {
			starts = append(starts, start)
		}
	}
	sort.Ints(starts)
	return starts
}
