// Command yanet-snapshot captures the configuration a YANET gateway
// serves and replays a capture onto another gateway.
//
//	dump    --endpoint grpc://[::1]:8080 --out ~/snapshots/fw3
//	restore --endpoint grpc://[::1]:8080 ~/snapshots/fw3
//	verify  --endpoint grpc://[::1]:8080 ~/snapshots/fw3
//	show    ~/snapshots/fw3
//
// A capture talks to the gateway over gRPC and needs nothing installed on
// the box it is taken from beyond this binary.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"iter"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// tokenEnvironment carries the authentication token, so a password never
// shows in the argument list of a process.
const tokenEnvironment = "YANET_SNAPSHOT_TOKEN"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		usage(os.Stderr)
		return 2
	}
	command, rest := args[0], args[1:]
	var err error
	switch command {
	case "dump":
		err = runDump(rest, os.Stdout)
	case "restore":
		err = runRestore(rest, os.Stdout)
	case "verify":
		err = runVerify(rest, os.Stdout)
	case "show":
		err = runShow(rest, os.Stdout)
	case "help", "-h", "--help":
		usage(os.Stdout)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", command)
		usage(os.Stderr)
		return 2
	}
	if err == nil {
		return 0
	}
	fmt.Fprintln(os.Stderr, "yanet-snapshot:", err)
	if errors.Is(err, errUsage) {
		return 2
	}
	return 1
}

// errUsage marks a command line the flag parser already explained.
var errUsage = errors.New("usage")

func usage(output io.Writer) {
	fmt.Fprint(output, `usage: yanet-snapshot <command> [flags]

  dump    --out DIR   capture the configuration of a gateway into DIR
  restore DIR         replay a snapshot onto a gateway
  verify  DIR         capture the gateway again and report how it differs from the snapshot
  show    DIR         describe a snapshot

dump also takes --compact, which writes each JSON document as one line.

The endpoint flags apply to dump, restore and verify:
  --endpoint grpc://[::1]:8080   also read from YANET_ENDPOINT
  --auth-token TOKEN             also read from YANET_SNAPSHOT_TOKEN
  --auth-basic USER:PASSWORD
  --ca FILE --cert FILE --key FILE --server-name NAME
  --timeout DURATION             0 leaves a call unbounded
`)
}

// endpointFlags gathers how to reach a gateway.
type endpointFlags struct {
	Address    string
	Token      string
	Basic      string
	CAFile     string
	CertFile   string
	KeyFile    string
	ServerName string
	Timeout    time.Duration
	Quiet      bool
}

// Register adds the flags to a flag set.
func (m *endpointFlags) Register(flags *flag.FlagSet) {
	flags.StringVar(&m.Address, "endpoint", environment("YANET_ENDPOINT", yanetsnap.DefaultEndpoint),
		"gateway address: grpc://host:port, grpcs://host:port, unix:///path or a bare host:port")
	flags.StringVar(&m.Token, "auth-token", "",
		"authentication token; "+tokenEnvironment+" when unset")
	flags.StringVar(&m.Basic, "auth-basic", "", "user:password of the basic authenticator")
	flags.StringVar(&m.CAFile, "ca", "", "PEM bundle that replaces the system roots")
	flags.StringVar(&m.CertFile, "cert", "", "client certificate for mutual TLS")
	flags.StringVar(&m.KeyFile, "key", "", "private key of the client certificate")
	flags.StringVar(&m.ServerName, "server-name", "", "name the server certificate is verified against")
	flags.DurationVar(&m.Timeout, "timeout", 0, "bound of every RPC; 0 leaves a call unbounded")
	flags.BoolVar(&m.Quiet, "quiet", false, "report only the result")
}

// Endpoint resolves the flags into what a connection needs.
func (m endpointFlags) Endpoint() (yanetsnap.Endpoint, error) {
	target, withTLS, err := yanetsnap.ParseEndpoint(m.Address)
	if err != nil {
		return yanetsnap.Endpoint{}, err
	}
	if (m.CertFile == "") != (m.KeyFile == "") {
		return yanetsnap.Endpoint{}, errors.New("--cert and --key go together")
	}
	token := m.Token
	if token == "" {
		token = os.Getenv(tokenEnvironment)
	}
	if m.Basic != "" {
		username, password, found := strings.Cut(m.Basic, ":")
		if !found {
			return yanetsnap.Endpoint{}, errors.New("--auth-basic takes user:password")
		}
		token = yanetsnap.BasicToken(username, password)
	}
	endpoint := yanetsnap.Endpoint{Target: target, Token: token, Timeout: m.Timeout}
	if withTLS || m.CAFile != "" || m.CertFile != "" || m.ServerName != "" {
		endpoint.TLS = &xgrpc.ClientTLSConfig{CAFile: m.CAFile, ServerName: m.ServerName}
		if m.CertFile != "" {
			endpoint.TLS.KeyPairs = []xgrpc.KeyPairConfig{fileKeyPair(m.CertFile, m.KeyFile)}
		}
	}
	return endpoint, nil
}

// fileKeyPair describes a client certificate in the shape the shared TLS
// configuration decodes.
func fileKeyPair(certificateFile, keyFile string) xgrpc.KeyPairConfig {
	return xgrpc.KeyPairConfig{
		Type: "file",
		Config: yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Value: "cert_file"},
			{Kind: yaml.ScalarNode, Value: certificateFile},
			{Kind: yaml.ScalarNode, Value: "key_file"},
			{Kind: yaml.ScalarNode, Value: keyFile},
		}},
	}
}

func environment(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// newFlags builds a flag set that reports a usage error the command returns.
func newFlags(command string, m *endpointFlags, positional string) *flag.FlagSet {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	m.Register(flags)
	flags.Usage = func() {
		fmt.Fprintf(flags.Output(), "usage: yanet-snapshot %s [flags] %s\n", command, positional)
		flags.PrintDefaults()
	}
	return flags
}

// parse reads the flags of a command that takes exactly one path.
//
// The flags may follow the path as well as precede it: the flag parser
// stops at the first argument that is no flag, so the arguments after
// the path are parsed again.
func parse(flags *flag.FlagSet, args []string) (string, error) {
	var paths []string
	for len(args) > 0 {
		if err := flags.Parse(args); err != nil {
			return "", errUsage
		}
		remaining := flags.Args()
		if len(remaining) == 0 {
			break
		}
		paths = append(paths, remaining[0])
		args = remaining[1:]
	}
	if len(paths) != 1 {
		flags.Usage()
		return "", errUsage
	}
	return paths[0], nil
}

// progress prints what a capture or a replay reaches, unless quieted.
func progressFor(output io.Writer, quiet bool) func(string) {
	if quiet {
		return func(string) {}
	}
	return func(message string) {
		fmt.Fprintln(output, message)
	}
}

func runDump(args []string, output io.Writer) error {
	var settings endpointFlags
	var out string
	var compact bool
	flags := newFlags("dump", &settings, "")
	flags.StringVar(&out, "out", "", "snapshot directory to create")
	flags.BoolVar(&compact, "compact", false, "write each JSON document as one line")
	if err := flags.Parse(args); err != nil {
		return errUsage
	}
	if out == "" || flags.NArg() != 0 {
		flags.Usage()
		return errUsage
	}
	endpoint, err := settings.Endpoint()
	if err != nil {
		return err
	}
	out, err = filepath.Abs(out)
	if err != nil {
		return err
	}
	connection, err := yanetsnap.Dial(endpoint)
	if err != nil {
		return err
	}
	defer connection.Close()
	writer, err := yanetsnap.NewWriter(out, settings.Address)
	if err != nil {
		return err
	}
	writer.Compact = compact
	ctx, cancel := endpoint.CallContext(context.Background())
	defer cancel()
	err = yanetsnap.Dump(ctx, connection, writer, yanetsnap.DumpOptions{
		Progress: progressFor(output, settings.Quiet),
	})
	// The capture already finished the directory; what it holds is read
	// back for the summary, so the summary never claims more than the
	// manifest does.
	if snapshot, loadErr := yanetsnap.Load(out); loadErr == nil {
		describe(output, snapshot)
	}
	fmt.Fprintf(output, "snapshot of %s is in %s\n", settings.Address, out)
	return err
}

func runRestore(args []string, output io.Writer) error {
	var settings endpointFlags
	var skip, only string
	var keepGoing bool
	flags := newFlags("restore", &settings, "SNAPSHOT")
	flags.StringVar(&skip, "skip", "", "passes to leave out, comma separated: "+strings.Join(yanetsnap.Sections, ", "))
	flags.StringVar(&only, "only", "", "module types whose configs to replay, comma separated; every type when unset")
	flags.BoolVar(&keepGoing, "keep-going", false, "replay on past a failure and report every failure at the end")
	path, err := parse(flags, args)
	if err != nil {
		return err
	}
	endpoint, err := settings.Endpoint()
	if err != nil {
		return err
	}
	snapshot, err := yanetsnap.Load(path)
	if err != nil {
		return err
	}
	for _, issue := range snapshot.Issues {
		fmt.Fprintln(output, "not captured: "+issue)
	}
	// A snapshot that misses an object of the configuration is refused
	// before anything is written: replayed in part, it would leave the
	// gateway in a configuration that is neither its own nor the captured
	// one.
	if missed := snapshot.Missed(); len(missed) > 0 {
		return fmt.Errorf("%d objects of the configuration were not captured", len(missed))
	}
	skipped, err := list(skip)
	if err != nil {
		return err
	}
	types, err := list(only)
	if err != nil {
		return err
	}
	options := yanetsnap.RestoreOptions{
		Skip:        skipped,
		ConfigTypes: types,
		KeepGoing:   keepGoing,
		Progress:    progressFor(output, settings.Quiet),
	}
	connection, err := yanetsnap.Dial(endpoint)
	if err != nil {
		return err
	}
	defer connection.Close()
	ctx, cancel := endpoint.CallContext(context.Background())
	defer cancel()
	report, err := snapshot.Restore(ctx, connection, options)
	for _, unsupported := range report.Unsupported {
		fmt.Fprintln(output, "not replayed: "+unsupported)
	}
	for _, failure := range report.Failures {
		fmt.Fprintln(output, "failed: "+failure.String())
	}
	fmt.Fprintf(output, "replayed %d objects onto %s\n", report.Applied, settings.Address)
	// The gateway holds another configuration than the snapshot: an object
	// nothing in the tool writes is missing from it.
	var problems []error
	if len(report.Unsupported) > 0 {
		problems = append(problems, fmt.Errorf("%d objects were not replayed", len(report.Unsupported)))
	}
	return errors.Join(append(problems, err)...)
}

func runVerify(args []string, output io.Writer) error {
	var settings endpointFlags
	flags := newFlags("verify", &settings, "SNAPSHOT")
	path, err := parse(flags, args)
	if err != nil {
		return err
	}
	endpoint, err := settings.Endpoint()
	if err != nil {
		return err
	}
	expected, err := yanetsnap.Load(path)
	if err != nil {
		return err
	}
	connection, err := yanetsnap.Dial(endpoint)
	if err != nil {
		return err
	}
	defer connection.Close()
	temporary, err := os.MkdirTemp("", "yanet-snapshot-verify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temporary)
	writer, err := yanetsnap.NewWriter(temporary, settings.Address)
	if err != nil {
		return err
	}
	writer.Compact = true
	ctx, cancel := endpoint.CallContext(context.Background())
	defer cancel()
	// A read the target refuses is a difference like any other: the
	// capture records it and the comparison reports the object.
	err = yanetsnap.Dump(ctx, connection, writer, yanetsnap.DumpOptions{
		Progress: progressFor(output, settings.Quiet),
	})
	if _, recorded := errors.AsType[*yanetsnap.CaptureProblem](err); !recorded && err != nil {
		return err
	}
	actual, err := yanetsnap.Load(temporary)
	if err != nil {
		return err
	}
	differences := yanetsnap.Compare(expected, actual, yanetsnap.CompareOptions{Messages: true})
	if len(differences) == 0 {
		fmt.Fprintf(output, "%s matches %s\n", settings.Address, path)
		return nil
	}
	fmt.Fprintf(output, "%s differs from %s:\n", settings.Address, path)
	for _, difference := range differences {
		fmt.Fprintln(output, "  "+difference)
	}
	return fmt.Errorf("%d differences", len(differences))
}

func runShow(args []string, output io.Writer) error {
	if len(args) != 1 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(output, "usage: yanet-snapshot show SNAPSHOT")
		return errUsage
	}
	snapshot, err := yanetsnap.Load(args[0])
	if err != nil {
		return err
	}
	describe(output, snapshot)
	return nil
}

// describe prints what a snapshot holds.
func describe(output io.Writer, snapshot *yanetsnap.Snapshot) {
	instance := snapshot.Instance
	fmt.Fprintf(output, "captured %s from %s%s\n",
		snapshot.Manifest.CreatedAt.Local().Format(time.RFC3339),
		snapshot.Manifest.Endpoint,
		map[bool]string{true: "", false: " (incomplete)"}[snapshot.Manifest.Complete],
	)
	table := tabwriter.NewWriter(output, 0, 0, 2, ' ', 0)

	fmt.Fprintf(table, "instance:\t%d (numa %d)\n", instance.InstanceIdx(), instance.NumaIdx())
	fmt.Fprintf(table, "modules:\t%s\n", strings.Join(moduleTypeNames(instance), ", "))

	counts := map[string]int{}
	for config := range instance.AllCpConfigs() {
		counts[string(config.Type())]++
	}
	for _, moduleType := range sortedKeys(counts) {
		fmt.Fprintf(table, "configs %s:\t%d\n", moduleType, counts[moduleType])
	}
	fmt.Fprintf(table, "functions:\t%d\n", instance.FunctionsLength())
	for function := range instance.AllFunctions() {
		fmt.Fprintf(table, "  %s:\t%s\n", string(function.Name()), describeChains(function))
	}
	fmt.Fprintf(table, "pipelines:\t%d\n", instance.PipelinesLength())
	for pipeline := range instance.AllPipelines() {
		fmt.Fprintf(table, "  %s:\t", pipeline.Name())
		for idx := range pipeline.FunctionsLength() {
			if idx > 0 {
				fmt.Fprint(table, ", ")
			}
			table.Write(pipeline.Functions(idx))
		}
		fmt.Fprintln(table)
	}
	fmt.Fprintf(table, "devices:\t%d\n", instance.DevicesLength())
	for device := range instance.AllDevices() {
		fmt.Fprintf(table, "  %s/%s:\tin [%s] out [%s]\n",
			string(device.Type()), string(device.Name()),
			describePipelines(device.AllInputPipelines()),
			describePipelines(device.AllOutputPipelines()),
		)
	}
	fmt.Fprintf(table, "fwstate maps:\t%d\n", len(snapshot.Maps))
	fmt.Fprintf(table, "rings:\t%d\n", len(snapshot.Rings))
	for agent := range instance.AllAgents() {
		for agentInstance := range agent.AllInstances() {
			fmt.Fprintf(table, "agent %s:\tlimit %s, free %s\n",
				string(agent.Name()),
				byteSize(agentInstance.MemoryLimit()),
				byteSize(agentInstance.FreeBytes()),
			)
		}
	}
	table.Flush()
	for _, issue := range snapshot.Issues {
		fmt.Fprintln(output, "not captured: "+issue)
	}
}

func describeChains(function ynfb.FunctionInfo) string {
	chains := make([]string, 0, function.ChainsLength())
	for chain := range function.AllChains() {
		modules := make([]string, 0, chain.ModulesLength())
		for module := range chain.AllModules() {
			modules = append(modules, string(module.Type())+":"+string(module.Name()))
		}
		chains = append(chains, fmt.Sprintf("%s:%d=[%s]", chain.Name(), chain.Weight(), strings.Join(modules, ", ")))
	}
	return strings.Join(chains, " ")
}

func describePipelines(pipelines iter.Seq[ynfb.DevicePipelineInfo]) string {
	var names []string
	for pipeline := range pipelines {
		names = append(names, fmt.Sprintf("%s:%d", pipeline.Name(), pipeline.Weight()))
	}
	if len(names) == 0 {
		return "-"
	}
	return strings.Join(names, ", ")
}

func moduleTypeNames(instance *ynfb.InstanceInfo) []string {
	names := make([]string, 0, instance.DpModulesLength())
	for module := range instance.AllDpModules() {
		names = append(names, string(module.Name()))
	}
	sort.Strings(names)
	return names
}

func sortedKeys[Value any](objects map[string]Value) []string {
	keys := make([]string, 0, len(objects))
	for key := range objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func byteSize(bytes uint64) string {
	switch unit := uint64(1 << 30); {
	case bytes >= unit:
		return fmt.Sprintf("%.1f GiB", float64(bytes)/float64(unit))
	case bytes >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(bytes)/float64(1<<20))
	case bytes >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(bytes)/float64(1<<10))
	}
	return fmt.Sprintf("%d B", bytes)
}

// list turns a comma separated flag into a set.
func list(flag string) (map[string]bool, error) {
	if strings.TrimSpace(flag) == "" {
		return nil, nil
	}
	values := map[string]bool{}
	for value := range strings.SplitSeq(flag, ",") {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		values[value] = true
	}
	return values, nil
}
