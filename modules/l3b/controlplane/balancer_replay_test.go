//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/gopacket/gopacket/pcapgo"
	"github.com/stretchr/testify/require"

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// replayDispatcher selects only the binaries installed beside the specified L3B client.
func replayDispatcher(t *testing.T) string {
	t.Helper()
	client := os.Getenv("YANET_L3B_CLI")
	require.True(t, filepath.IsAbs(client), "set YANET_L3B_CLI to the absolute path of the installed client")
	dir := filepath.Dir(client)
	require.FileExists(t, client)
	require.FileExists(t, filepath.Join(dir, "yanet-cli-balancer"))
	t.Setenv("PATH", dir)
	return filepath.Join(dir, "yanet-cli")
}

func Test_L3BModule_BalancerReplay(t *testing.T) {
	dir := os.Getenv("YANET1_UNITS")
	if dir == "" {
		t.Skip("set YANET1_UNITS to the pinned 001_one_port directory")
	}
	binary := replayDispatcher(t)
	for _, key := range []string{"YANET_FORMAT", "YANET_FORMAT_KEYS", "YANET_FORMAT_COLUMNS"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	for _, unit := range []string{"048_acl_balancer_route", "049_balancer_pure_l3", "049_balancer_real_ipv4", "049_balancer_reload", "056_balancer_ops", "055_balancer_wlc"} {
		t.Run(unit, func(t *testing.T) {
			ctx := t.Context()
			fixture, err := os.ReadFile(filepath.Join(dir, unit, "autotest.yaml"))
			require.NoError(t, err)
			lines := strings.Split(string(fixture), "\n")
			var services []struct{ Scheduler string }
			for _, name := range []string{"controlplane.conf", "services.conf"} {
				config, err := os.ReadFile(filepath.Join(dir, unit, name))
				require.NoError(t, err)
				require.NotContains(t, strings.ToUpper(string(config)), "PURE_ROUND_ROBIN")
				if name == "services.conf" {
					require.NoError(t, json.Unmarshal(config, &services))
				}
			}
			require.NotEmpty(t, services)
			mode := services[0].Scheduler
			for _, service := range services {
				require.Equal(t, mode, service.Scheduler)
			}
			require.Contains(t, []string{"rr", "wrr", "wlc"}, mode)
			domain, err := objectshm.ClockDomain()
			require.NoError(t, err)
			type item struct {
				name, vip, proto string
				port             *uint32
				healthPort       *uint16
				addresses        []string
				weights          []uint32
			}
			var cases []item
			add := func(vip, proto string, port int, prefix string, first int, weights ...uint32) {
				tc := item{name: fmt.Sprintf("vs%d", len(cases)), vip: vip, proto: proto, weights: weights}
				if port >= 0 {
					tc.port = new(uint32(port))
					tc.healthPort = new(uint16(port))
				}
				for n := range weights {
					tc.addresses = append(tc.addresses, fmt.Sprintf("%s%d", prefix, first+n))
				}
				cases = append(cases, tc)
			}
			switch unit {
			case "048_acl_balancer_route":
				add("10.0.0.1", "tcp", 80, "2000::", 1, 1, 1)
				add("10.0.0.2", "tcp", 80, "2000::", 1, 1, 1, 1, 1)
				add("10.0.0.2", "tcp", 443, "2443::", 1, 1, 1, 1, 1)
				add("2001:dead:beef::1", "tcp", 80, "2000::", 1, 1, 1)
			case "049_balancer_pure_l3":
				add("10.0.0.16", "tcp", -1, "100.0.0.", 1, 1, 1, 1, 1)
				add("10.0.0.16", "udp", 0, "100.0.0.", 1, 1, 1, 1, 1)
				add("2004:dead:beef::1", "tcp", -1, "2006::", 1, 1, 1, 1, 1)
				add("2004:dead:beef::1", "udp", 80, "2006::", 1, 1, 1, 1, 1)
			case "049_balancer_real_ipv4":
				for _, proto := range []string{"tcp", "udp"} {
					add("10.0.0.16", proto, 80, "100.0.0.", 1, 1, 1, 1, 1)
					add("10.0.0.17", proto, 80, "2006::", 1, 1, 1, 1, 1)
					add("2004:dead:beef::1", proto, 80, "100.0.0.", 6, 1, 1, 1, 1)
				}
			case "049_balancer_reload":
				add("20.1.0.2", "tcp", 443, "2443::", 1, 4, 4, 4, 4, 4, 4, 4)
			case "056_balancer_ops":
				for _, proto := range []string{"tcp", "udp"} {
					add("10.0.0.6", proto, 80, "2056::", 1, 1, 1, 1, 1)
				}
			case "055_balancer_wlc":
				add("10.1.0.55", "tcp", 443, "2443::", 1, 2, 1, 1, 4)
			}
			var assignments []l3b.HealthAssignment
			for _, tc := range cases {
				assignment := l3b.HealthAssignment{ID: tc.name, VS: tc.name, Revision: "revision", ClockDomain: domain, LeaseMs: 30000}
				for _, address := range tc.addresses {
					assignment.Checks = append(assignment.Checks, l3b.HealthCheck{Address: address, Port: tc.healthPort, ID: address, Retries: new(uint8(0)), MaxAgeMs: 30000})
				}
				assignments = append(assignments, assignment)
			}
			dataplane, client, publisher, endpoint := sessionGatewayWithPublisher(t, assignments...)
			permit := func(kind pb.Kind, name string) []byte {
				t.Helper()
				grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
				require.NoError(t, err)
				return grant.Permit
			}
			parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
			require.NoError(t, err)
			var moduleToken []byte
			createAll := func() {
				bindings := &pb.BindingList{}
				for _, tc := range cases {
					service := &pb.VirtualService{Name: tc.name, Parent: &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation},
						Key:       &pb.VsKey{Vip: netip.MustParseAddr(tc.vip).AsSlice(), Protocol: pb.Transport_TRANSPORT_TCP.Enum(), Port: tc.port},
						Scheduler: pb.Scheduler_SCHEDULER_HASH.Enum(), SourceBaseIpv6: netip.MustParseAddr("2001:db8::1").AsSlice(),
						MaxSessionSlots: new(uint32(1024)), Reals: &pb.RealList{}}
					if tc.proto == "udp" {
						service.Key.Protocol = pb.Transport_TRANSPORT_UDP.Enum()
					}
					if mode == "wlc" {
						service.Scheduler = pb.Scheduler_SCHEDULER_WLC.Enum()
					}
					if unit == "056_balancer_ops" && tc.proto == "udp" {
						service.Ops = new(true)
					}
					if netip.MustParseAddr(tc.addresses[0]).Is4() {
						service.SourceBaseIpv6 = nil
						service.SourceBaseIpv4 = []byte{192, 0, 2, 1}
					}
					for n, address := range tc.addresses {
						service.Reals.Members = append(service.Reals.Members, &pb.Real{Key: &pb.RealKey{DestinationAddress: netip.MustParseAddr(address).AsSlice(), Port: tc.port}, InitialWeight: &tc.weights[n]})
					}
					created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, tc.name), InitialSessionSlots: new(uint32(1024))})
					require.NoError(t, err)
					ref := &pb.ObjectRef{Name: tc.name, Incarnation: created.Accepted.Incarnation}
					bindings.Members = append(bindings.Members, ref)
					status, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: tc.name})
					require.NoError(t, err)
					open := &pb.OpenHealthStreamRequest{AssignmentId: []byte(tc.name), ActivationId: status.Page.VsState.HealthActivationId}
					stream, err := client.OpenHealthStream(ctx, open)
					require.NoError(t, err)
					now, err := objectshm.MonotonicMillis()
					require.NoError(t, err)
					view := &pb.SubmitHealthViewRequest{Context: &pb.HealthContext{AssignmentId: open.AssignmentId, ActivationId: open.ActivationId, StreamId: stream.StreamId, Seq: 1, ConfigRevision: []byte("revision")}}
					for _, row := range status.Page.Reals {
						addr, _ := netip.AddrFromSlice(row.Real.Key.DestinationAddress)
						address := addr.String()
						view.Checks = append(view.Checks, &pb.CheckerEvidence{Vs: ref, Real: row.Real, CheckerId: []byte(address), ProbeId: []byte(address), Success: new(true), ProbeStartedMs: now, ProbeCompletedMs: now})
					}
					_, err = client.SubmitHealthView(ctx, view)
					require.NoError(t, err)
				}
				if moduleToken != nil {
					m, e := client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "balancer0", Bindings: bindings}, ExpectedToken: moduleToken})
					require.NoError(t, e)
					moduleToken = m.Accepted.Token
					return
				}
				module, err := client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "balancer0", Bindings: bindings}, Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "balancer0")})
				require.NoError(t, err)
				moduleToken = module.Accepted.Token
			}
			createAll()
			namedPipeline(t, dataplane, "balancer0")
			cli := func(command string, columns string) string {
				t.Helper()
				args := append([]string{"balancer", "--endpoint", "grpc://" + endpoint, "--auth", "none"}, strings.Fields(command)...)
				cmd := exec.CommandContext(ctx, binary, args...)
				if columns != "" {
					cmd.Env = append(os.Environ(), "YANET_FORMAT_COLUMNS="+columns)
				}
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				output, err := cmd.Output()
				require.NoError(t, err, "%s: %s", command, stderr.String())
				if strings.Contains(columns, "dummy_column") {
					require.Contains(t, stderr.String(), "The column name 'dummy_column'")
					require.Contains(t, stderr.String(), "Available column names")
				} else {
					require.Empty(t, stderr.String())
				}
				return string(output)
			}
			type backend struct{ vip, port, address string }
			type traffic struct{ connections, packets, bytes int }
			measured := map[backend]traffic{}
			type flow struct{ network, transport gopacket.Flow }
			active := map[flow]backend{}
			observe := func(frame, output []byte) {
				t.Helper()
				in := gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default)
				tcp, ok := in.Layer(layers.LayerTypeTCP).(*layers.TCP)
				if !ok {
					return
				}
				out := gopacket.NewPacket(output, layers.LayerTypeEthernet, gopacket.Default)
				key := flow{in.NetworkLayer().NetworkFlow(), tcp.TransportFlow()}
				port := strconv.Itoa(int(tcp.DstPort))
				if unit == "049_balancer_pure_l3" {
					key.transport = gopacket.Flow{}
					port = "n/s"
				}
				target := backend{key.network.Dst().String(), port, out.NetworkLayer().NetworkFlow().Dst().String()}
				stats := measured[target]
				stats.packets++
				stats.bytes += len(output)
				measured[target] = stats
				if previous, found := active[key]; found && previous != target {
					require.True(t, tcp.SYN)
					t.Logf("SYN %s: %s -> %s", key.network, previous.address, target.address)
				}
				active[key] = target
			}
			checkPlacement := func(want, got string, filtered bool) {
				t.Helper()
				expected := strings.Split(strings.TrimSuffix(want, "\n"), "\n")
				actual := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
				require.Len(t, actual, len(expected))
				require.Equal(t, expected[:2], actual[:2])
				var totals [2]traffic
				for idx := 2; idx < len(actual); idx++ {
					ref, row := strings.Fields(expected[idx]), strings.Fields(actual[idx])
					require.Len(t, row, 12)
					require.Equal(t, ref[:9], row[:9])
					target := backend{row[1], row[3], row[5]}
					stats := measured[target]
					for _, dst := range active {
						if dst == target {
							stats.connections++
						}
					}
					for n, cells := range [][]string{ref, row} {
						var values traffic
						_, err := fmt.Sscan(strings.Join(cells[9:], " "), &values.connections, &values.packets, &values.bytes)
						require.NoError(t, err)
						if n == 1 {
							require.Equal(t, stats, values, "%v", target)
						}
						totals[n].connections += values.connections
						totals[n].packets += values.packets
						totals[n].bytes += values.bytes
					}
				}
				if !filtered {
					require.Equal(t, totals[0], totals[1])
				}
			}
			check := func(line int) {
				t.Helper()
				command := strings.TrimSpace(lines[line-1])
				var columns string
				if strings.HasPrefix(command, "YANET_FORMAT_COLUMNS=") {
					columns, command, _ = strings.Cut(strings.TrimPrefix(command, "YANET_FORMAT_COLUMNS="), " ")
				}
				require.True(t, command == "balancer" || strings.HasPrefix(command, "balancer "))
				got := cli(strings.TrimSpace(strings.TrimPrefix(command, "balancer")), columns)
				var want strings.Builder
				scheduler := strings.Index(strings.TrimPrefix(lines[line], "    "), "scheduler")
				for _, row := range lines[line:] {
					if !strings.HasPrefix(row, "    ") {
						break
					}
					row = row[4:]
					if scheduler >= 0 && len(row) >= scheduler+9 {
						if strings.TrimSpace(row[scheduler:scheduler+9]) == mode && mode != "wlc" {
							row = row[:scheduler] + "hash     " + row[scheduler+9:]
						}
					}
					want.WriteString(row + "\n")
				}
				if got != want.String() {
					t.Logf("%s:%d DIFF\nwant:\n%sactual:\n%s", unit, line, want.String(), got)
				} else {
					t.Logf("%s:%d MATCH", unit, line)
				}
				switch unit {
				case "048_acl_balancer_route":
					switch line {
					case 44, 154, 247:
						require.Equal(t, strings.Replace(want.String(), "route0", "n/s", 1), got)
						return
					case 68, 84, 90, 178, 194, 200:
						checkPlacement(want.String(), got, line == 90 || line == 200)
						return
					}
				case "049_balancer_pure_l3":
					if line == 67 {
						checkPlacement(want.String(), got, false)
						return
					}
				case "055_balancer_wlc":
					checkPlacement(want.String(), got, false)
					return
				}
				require.Equal(t, want.String(), got)
			}
			send := func(name string) {
				t.Helper()
				file, err := os.Open(filepath.Join(dir, unit, name))
				require.NoError(t, err)
				defer file.Close()
				reader, err := pcapgo.NewReader(file)
				require.NoError(t, err)
				for {
					frame, _, err := reader.ReadPacketData()
					if err == io.EOF {
						break
					}
					require.NoError(t, err)
					result, err := dataplane.Round(0, 0, frame)
					require.NoError(t, err)
					if unit == "048_acl_balancer_route" || unit == "049_balancer_pure_l3" || mode == "wlc" {
						for _, output := range result.Output {
							observe(frame, output)
						}
					}
				}
			}
			switch unit {
			case "048_acl_balancer_route":
				cli("real enable balancer0 10.0.0.1 tcp 80 2000::1 80", "")
				cli("real enable balancer0 2001:dead:beef::1 tcp 80 2000::2 80", "")
				cli("real flush", "")
				send("001-send.pcap")
				cli("real enable balancer0 10.0.0.1 tcp 80 2000::2 80", "")
				cli("real enable balancer0 2001:dead:beef::1 tcp 80 2000::1 80", "")
				cli("real flush", "")
				send("002-send.pcap")
				cli("real enable balancer0 10.0.0.2 tcp 80 2000::1 80", "")
				cli("real enable balancer0 10.0.0.2 tcp 80 2000::2 80", "")
				cli("real enable balancer0 10.0.0.2 tcp 80 2000::3 80", "")
				cli("real enable balancer0 10.0.0.2 tcp 80 2000::4 80", "")
				cli("real enable balancer0 10.0.0.2 tcp 443 2443::1 443", "")
				cli("real enable balancer0 10.0.0.2 tcp 443 2443::2 443", "")
				cli("real enable balancer0 10.0.0.2 tcp 443 2443::3 443", "")
				cli("real enable balancer0 10.0.0.2 tcp 443 2443::4 443", "")
				cli("real flush", "")
				send("003-send.pcap")
				send("004-send.pcap")
				send("005-send.pcap")
				time.Sleep(4 * time.Second)
				check(44)
				check(49)
				check(57)
				check(63)
				check(68)
				check(84)
				check(90)
				cli("real disable balancer0 10.0.0.1 tcp 80 2000::1 80", "")
				cli("real disable balancer0 2001:dead:beef::1 tcp 80 2000::2 80", "")
				cli("real disable balancer0 10.0.0.1 tcp 80 2000::2 80", "")
				cli("real disable balancer0 2001:dead:beef::1 tcp 80 2000::1 80", "")
				cli("real disable balancer0 10.0.0.2 tcp 80 2000::1 80", "")
				cli("real disable balancer0 10.0.0.2 tcp 80 2000::2 80", "")
				cli("real disable balancer0 10.0.0.2 tcp 80 2000::3 80", "")
				cli("real disable balancer0 10.0.0.2 tcp 80 2000::4 80", "")
				cli("real disable balancer0 10.0.0.2 tcp 443 2443::1 443", "")
				cli("real disable balancer0 10.0.0.2 tcp 443 2443::2 443", "")
				cli("real disable balancer0 10.0.0.2 tcp 443 2443::3 443", "")
				cli("real disable balancer0 10.0.0.2 tcp 443 2443::4 443", "")
				cli("real flush", "")
				send("006-send.pcap")
				cli("real enable balancer0 10.0.0.1 tcp 80 2000::1 80", "")
				cli("real enable balancer0 2001:dead:beef::1 tcp 80 2000::2 80", "")
				cli("real enable balancer0 10.0.0.1 tcp 80 2000::2 80", "")
				cli("real enable balancer0 2001:dead:beef::1 tcp 80 2000::1 80", "")
				cli("real enable balancer0 10.0.0.2 tcp 80 2000::1 80", "")
				cli("real enable balancer0 10.0.0.2 tcp 80 2000::2 80", "")
				cli("real enable balancer0 10.0.0.2 tcp 80 2000::3 80", "")
				cli("real enable balancer0 10.0.0.2 tcp 80 2000::4 80", "")
				cli("real enable balancer0 10.0.0.2 tcp 443 2443::1 443", "")
				cli("real enable balancer0 10.0.0.2 tcp 443 2443::2 443", "")
				cli("real enable balancer0 10.0.0.2 tcp 443 2443::3 443", "")
				cli("real enable balancer0 10.0.0.2 tcp 443 2443::4 443", "")
				cli("real flush", "")
				send("007-send.pcap")
				send("008-send.pcap")
				cli("real disable balancer0 10.0.0.1 tcp 80 2000::1 80", "")
				cli("real disable balancer0 2001:dead:beef::1 tcp 80 2000::2 80", "")
				cli("real disable balancer0 10.0.0.1 tcp 80 2000::2 80", "")
				cli("real disable balancer0 2001:dead:beef::1 tcp 80 2000::1 80", "")
				cli("real disable balancer0 10.0.0.2 tcp 80 2000::1 80", "")
				cli("real disable balancer0 10.0.0.2 tcp 80 2000::2 80", "")
				cli("real disable balancer0 10.0.0.2 tcp 80 2000::3 80", "")
				cli("real disable balancer0 10.0.0.2 tcp 80 2000::4 80", "")
				cli("real disable balancer0 10.0.0.2 tcp 443 2443::1 443", "")
				cli("real disable balancer0 10.0.0.2 tcp 443 2443::2 443", "")
				cli("real disable balancer0 10.0.0.2 tcp 443 2443::3 443", "")
				cli("real disable balancer0 10.0.0.2 tcp 443 2443::4 443", "")
				cli("real flush", "")
				time.Sleep(4 * time.Second)
				check(154)
				check(159)
				check(167)
				check(173)
				check(178)
				check(194)
				check(200)
				for range 2 {
					m, e := client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "balancer0", Bindings: &pb.BindingList{}}, ExpectedToken: moduleToken})
					require.NoError(t, e)
					moduleToken = m.Accepted.Token
					for _, tc := range cases {
						snap, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: tc.name})
						require.NoError(t, err)
						_, err = client.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequest{Name: tc.name, ExpectedToken: snap.Page.Accepted.Token})
						require.NoError(t, err)
					}
					createAll()
				}
				check(247)
				check(252)
				check(260)
				check(266)
				check(271)
				check(287)
				check(293)
			case "049_balancer_pure_l3":
				cli("real enable balancer0 10.0.0.16 tcp any 100.0.0.1 any", "")
				cli("real enable balancer0 10.0.0.16 udp 0 100.0.0.1 0", "")
				cli("real enable balancer0 10.0.0.16 udp 0 100.0.0.2 0", "")
				cli("real enable balancer0 10.0.0.16 udp 0 100.0.0.3 0", "")
				cli("real enable balancer0 10.0.0.16 udp 0 100.0.0.4 0", "")
				cli("real enable balancer0 2004:dead:beef::1 tcp any 2006::1 any", "")
				cli("real enable balancer0 2004:dead:beef::1 udp 80 2006::1 80", "")
				cli("real enable balancer0 2004:dead:beef::1 udp 80 2006::2 80", "")
				cli("real enable balancer0 2004:dead:beef::1 udp 80 2006::3 80", "")
				cli("real enable balancer0 2004:dead:beef::1 udp 80 2006::4 80", "")
				cli("real flush", "")
				check(20)
				send("001-send.pcap")
				cli("real enable balancer0 10.0.0.16 tcp any 100.0.0.2 any", "")
				cli("real enable balancer0 10.0.0.16 tcp any 100.0.0.3 any", "")
				cli("real enable balancer0 10.0.0.16 tcp any 100.0.0.4 any", "")
				cli("real enable balancer0 2004:dead:beef::1 tcp any 2006::2 any", "")
				cli("real enable balancer0 2004:dead:beef::1 tcp any 2006::3 any", "")
				cli("real enable balancer0 2004:dead:beef::1 tcp any 2006::4 any", "")
				cli("real flush", "")
				time.Sleep(1 * time.Second)
				send("002-send.pcap")
				time.Sleep(1 * time.Second)
				send("003-send.pcap")
				time.Sleep(1 * time.Second)
				send("004-send.pcap")
				check(67)
			case "049_balancer_real_ipv4":
				cli("real enable balancer0 10.0.0.16 tcp 80 100.0.0.1 80", "")
				cli("real enable balancer0 10.0.0.16 tcp 80 100.0.0.2 80", "")
				cli("real enable balancer0 10.0.0.16 udp 80 100.0.0.3 80", "")
				cli("real enable balancer0 10.0.0.16 udp 80 100.0.0.4 80", "")
				cli("real enable balancer0 10.0.0.17 tcp 80 2006::1 80", "")
				cli("real enable balancer0 10.0.0.17 tcp 80 2006::2 80", "")
				cli("real enable balancer0 10.0.0.17 udp 80 2006::3 80", "")
				cli("real enable balancer0 10.0.0.17 udp 80 2006::4 80", "")
				cli("real enable balancer0 2004:dead:beef::1 tcp 80 100.0.0.6 80", "")
				cli("real enable balancer0 2004:dead:beef::1 tcp 80 100.0.0.7 80", "")
				cli("real enable balancer0 2004:dead:beef::1 udp 80 100.0.0.8 80", "")
				cli("real enable balancer0 2004:dead:beef::1 udp 80 100.0.0.9 80", "")
				cli("real flush", "")
				send("001-send.pcap")
				time.Sleep(1 * time.Second)
				check(28)
				check(56)
				check(68)
				check(80)
				time.Sleep(59 * time.Second)
				check(93)
				check(105)
				check(117)
			case "049_balancer_reload":
				replaceVS := func(version string) {
					snapshot, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: "vs0"})
					require.NoError(t, err)
					vs, _, _, err := pb.DecodeVirtualServiceExport(snapshot.Page.Chunk)
					require.NoError(t, err)
					vs.Metadata = &version
					_, err = client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: vs, ExpectedToken: snapshot.Page.Accepted.Token})
					require.NoError(t, err)
				}
				cli("real enable balancer0 20.1.0.2 tcp 443 2443::1 443", "")
				cli("real flush", "")
				send("001-send.pcap")
				check(18)
				cli("real enable balancer0 20.1.0.2 tcp 443 2443::2 443", "")
				cli("real flush", "")
				send("002-send.pcap")
				check(39)
				cli("real enable balancer0 20.1.0.2 tcp 443 2443::3 443", "")
				cli("real flush", "")
				send("003-send.pcap")
				check(60)
				replaceVS("switch")
				cli("real enable balancer0 20.1.0.2 tcp 443 2443::4 443", "")
				cli("real flush", "")
				send("004-send.pcap")
				check(81)
				cli("real enable balancer0 20.1.0.2 tcp 443 2443::5 443", "")
				cli("real flush", "")
				send("005-send.pcap")
				check(102)
				cli("real enable balancer0 20.1.0.2 tcp 443 2443::6 443", "")
				cli("real flush", "")
				send("006-send.pcap")
				replaceVS("postupdate")
				check(122)
				send("007-send.pcap")
				check(137)
			case "056_balancer_ops":
				cli("real enable balancer0 10.0.0.6 tcp 80 2056::1 80", "")
				cli("real enable balancer0 10.0.0.6 tcp 80 2056::2 80", "")
				cli("real enable balancer0 10.0.0.6 udp 80 2056::3 80", "")
				cli("real enable balancer0 10.0.0.6 udp 80 2056::4 80", "")
				cli("real flush", "")
				send("001-send.pcap")
				check(16)
				send("002-send.pcap")
				check(30)
				cli("real enable balancer0 10.0.0.6 udp 80 2056::1 80", "")
				cli("real enable balancer0 10.0.0.6 udp 80 2056::2 80", "")
				cli("real flush", "")
				send("002-send.pcap")
				check(47)
			case "055_balancer_wlc":
				cli("real enable balancer0 10.1.0.55 tcp 443 2443::1 443", "")
				cli("real enable balancer0 10.1.0.55 tcp 443 2443::2 443", "")
				cli("real enable balancer0 10.1.0.55 tcp 443 2443::3 443", "")
				cli("real flush", "")
				send("001-send.pcap")
				check(14)
				cli("real enable balancer0 10.1.0.55 tcp 443 2443::4 443", "")
				cli("real flush", "")
				send("002-send.pcap")
				check(30)
				// External workers need explicit rounds for sampling and confirmation.
				request, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				tick := time.NewTicker(time.Millisecond)
				defer tick.Stop()
				for range 2 {
					done := make(chan error, 1)
					go func() { done <- publisher.RecomputeWLC(request) }()
				sampling:
					for {
						select {
						case err := <-done:
							require.NoError(t, err)
							break sampling
						case <-tick.C:
							_, err := dataplane.Round(0, 0)
							require.NoError(t, err)
						}
					}
				}
				status, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: cases[0].name})
				require.NoError(t, err)
				wlc := status.Page.VsState.Wlc
				require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FRESH, wlc.GetFreshness())
				require.NotEmpty(t, wlc.GetConfirmationId())
				require.True(t, wlc.GetApplicable())
				require.Len(t, status.Page.Reals, 4)
				adapted := false
				for _, real := range status.Page.Reals {
					require.True(t, real.GetEffectiveEnabled())
					require.NotNil(t, real.SelectorWeight)
					require.NotNil(t, real.ConfiguredWeight)
					if real.GetSelectorWeight() != *real.ConfiguredWeight {
						adapted = true
					}
				}
				require.True(t, adapted, "WLC kept all configured weights")
				inventory, err := client.ListReals(ctx, &pb.ListRealsRequest{
					Scope: &pb.ListScope{Vs: status.Page.Vs}, Include: []pb.Include{pb.Include_INCLUDE_RUNTIME},
				})
				require.NoError(t, err)
				require.Len(t, inventory.Rows, len(status.Page.Reals))
				weights := make(map[string]uint32)
				for _, real := range status.Page.Reals {
					weights[string(real.Real.Incarnation)] = *real.SelectorWeight
				}
				for _, row := range inventory.Rows {
					weight, ok := weights[string(row.Real.Incarnation)]
					require.True(t, ok)
					require.Equal(t, &weight, row.Runtime.SelectorWeight)
				}
				send("003-send.pcap")
				check(44)
			}
		})
	}
}
