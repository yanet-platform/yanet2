package yanetsnap

import (
	"context"
	"fmt"
	"iter"
	"slices"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	trafgenfb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenfb/v1"
	routemplspb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplspb/v1"
)

// ReadInstance reads the registries a gateway serves now: the modules,
// the configs, the functions, the pipelines, the agents and the devices.
func ReadInstance(ctx context.Context, connection grpc.ClientConnInterface) (*ynfb.InstanceInfo, error) {
	response, err := ynfb.NewInspectServiceClient(connection).Inspect(ctx, ynfb.NewInspectRequest())
	if err != nil {
		return nil, fmt.Errorf("read instance: %s", describeError(err))
	}
	instance := response.InstanceInfo(nil)
	if instance == nil {
		return nil, fmt.Errorf("read instance: missing instance description")
	}
	return instance, nil
}

// CompareRegistries reports how the registries of two instances differ,
// one line per difference; no line means both hold the same modules,
// configs, functions, pipelines and device bindings.
//
// Only names and bindings are compared, which downloads no ruleset;
// Compare reads every message. The objects except names, by the kind of
// object and the name, are left out on both sides: what a replay reports
// as not replayed is not reported again as a difference.
func CompareRegistries(expected, actual *ynfb.InstanceInfo, except map[string]bool) []string {
	differences := []string{}
	note := func(object, format string, args ...any) {
		if !except[object] {
			differences = append(differences, fmt.Sprintf(format, args...))
		}
	}

	expectedTypes, actualTypes := moduleTypesOf(expected), moduleTypesOf(actual)
	for _, moduleType := range expectedTypes {
		if !slices.Contains(actualTypes, moduleType) {
			note("module type "+moduleType, "module type %s is not loaded", moduleType)
		}
	}

	expectedConfigs, actualConfigs := map[string]bool{}, map[string]bool{}
	for config := range expected.AllCpConfigs() {
		expectedConfigs[string(config.Type())+"/"+string(config.Name())] = true
	}
	for config := range actual.AllCpConfigs() {
		actualConfigs[string(config.Type())+"/"+string(config.Name())] = true
	}
	compareNames("config", expectedConfigs, actualConfigs, note)

	expectedFunctions, actualFunctions := map[string]bool{}, map[string]bool{}
	for function := range expected.AllFunctions() {
		expectedFunctions[string(function.Name())] = true
	}
	for function := range actual.AllFunctions() {
		actualFunctions[string(function.Name())] = true
	}
	compareNames("function", expectedFunctions, actualFunctions, note)

	expectedPipelines, actualPipelines := map[string]bool{}, map[string]bool{}
	for pipeline := range expected.AllPipelines() {
		expectedPipelines[string(pipeline.Name())] = true
	}
	for pipeline := range actual.AllPipelines() {
		actualPipelines[string(pipeline.Name())] = true
	}
	compareNames("pipeline", expectedPipelines, actualPipelines, note)

	expectedDevices, actualDevices := map[string]ynfb.DeviceInfo{}, map[string]ynfb.DeviceInfo{}
	for device := range expected.AllDevices() {
		expectedDevices[string(device.Name())] = device
	}
	for device := range actual.AllDevices() {
		actualDevices[string(device.Name())] = device
	}
	for _, name := range sortedKeys(expectedDevices) {
		captured := expectedDevices[name]
		deviceType := string(captured.Type())
		device, ok := actualDevices[name]
		switch {
		case !ok:
			note("device "+deviceType+"/"+name, "device %s/%s is missing", deviceType, name)
		case string(device.Type()) != deviceType ||
			describeBindings(device) != describeBindings(captured):
			note("device "+deviceType+"/"+name, "device %s/%s differs: snapshot %s %s, target %s %s",
				deviceType, name, deviceType, describeBindings(captured),
				string(device.Type()), describeBindings(device))
		}
	}
	for _, name := range sortedKeys(actualDevices) {
		if _, ok := expectedDevices[name]; !ok {
			device := actualDevices[name]
			deviceType := string(device.Type())
			note("device "+deviceType+"/"+name, "device %s/%s is not in the snapshot", deviceType, name)
		}
	}
	return differences
}

// compareNames reports the objects one side misses. The note of the caller
// receives the kind of object and its name before the line, and may drop
// the line.
func compareNames(
	kind string,
	expected, actual map[string]bool,
	note func(object, format string, args ...any),
) {
	for _, name := range sortedKeys(expected) {
		if !actual[name] {
			note(kind+" "+name, "%s %s is missing", kind, name)
		}
	}
	for _, name := range sortedKeys(actual) {
		if !expected[name] {
			note(kind+" "+name, "%s %s is not in the snapshot", kind, name)
		}
	}
}

func moduleTypesOf(instance *ynfb.InstanceInfo) []string {
	types := make([]string, 0, instance.DpModulesLength())
	for module := range instance.AllDpModules() {
		types = append(types, string(module.Name()))
	}
	slices.Sort(types)
	return types
}

// CompareOptions tunes a comparison.
type CompareOptions struct {
	// Messages compares each object by its whole message.
	//
	// Off, only the names of the objects and the bindings of the devices
	// are compared, which costs no download of a ruleset.
	Messages bool
	// Except names the objects to leave out on both sides, by the kind of
	// object and its name, such as config pdump/capture0.
	Except map[string]bool
}

// Compare reports how a replayed gateway differs from the snapshot it was
// replayed from, one line per difference; no line means the configuration
// matches.
//
// Every object a capture names takes part, read or not: the registries
// name the configs, the functions, the pipelines and the devices, and the
// listing of the maps and of the rings names them. An object one side does
// not hold is reported, and so is one whose read failed, since nothing
// then vouches for what it holds. With messages on, each object is
// compared by what a read returns: a device and a generator by their whole
// messages, the frames of a generator included, and a map by its kind and
// its sizing. The prefixes of a config of multipoint labels are compared
// whatever their order, as two reads of one config may spell them in
// another order, the nexthops of each in theirs. An object the target
// holds beyond the snapshot is reported too: a replay leaves such an
// object in place, and it may change what the dataplane forwards.
func Compare(expected, actual *Snapshot, options CompareOptions) []string {
	differences := []string{}
	note := func(object, format string, args ...any) {
		if !options.Except[object] {
			differences = append(differences, fmt.Sprintf(format, args...))
		}
	}

	expectedTypes, actualTypes := moduleTypes(expected), moduleTypes(actual)
	for _, moduleType := range expectedTypes {
		if !slices.Contains(actualTypes, moduleType) {
			note("module type "+moduleType, "module type %s is not loaded", moduleType)
		}
	}

	compareObjects("config", indexConfigs(expected), indexConfigs(actual), equalConfig, options, note)
	compareObjects("function", indexFunctions(expected), indexFunctions(actual), (*ynfb.Function).Equal, options, note)
	compareObjects("pipeline", indexPipelines(expected), indexPipelines(actual), (*ynfb.Pipeline).Equal, options, note)
	// A device one instance lacks is reported once, by its bindings.
	both := devicesInBoth(expected, actual)
	compareObjects("device", indexDeviceMessages(expected, both), indexDeviceMessages(actual, both), equalConfig, options, note)
	compareObjects("frames", indexFrames(expected, both), indexFrames(actual, both), equalFrames, options, note)

	compareRead("fwstate map", indexMaps(expected, options.Messages), indexMaps(actual, options.Messages), note)
	compareRead("ring", indexRings(expected), indexRings(actual), note)
	compareRead("device", indexDevices(expected), indexDevices(actual), note)

	// A class one snapshot could not list says nothing about the objects
	// of the gateway, on whichever side it is.
	for _, miss := range expected.ListingMisses {
		note(miss.Class+" list", "%s were not captured: %s", miss.Class, miss.Reason)
	}
	for _, miss := range actual.ListingMisses {
		note(miss.Class+" list", "%s could not be listed on the target: %s", miss.Class, miss.Reason)
	}
	return differences
}

func moduleTypes(snapshot *Snapshot) []string {
	return moduleTypesOf(snapshot.Instance)
}

// compareObjects reports the objects one side misses and those whose
// messages differ.
//
// An object the capture holds no message for cannot be vouched for: a read
// that failed leaves nothing to compare the target with.
func compareObjects[Value comparable](
	kind string,
	expected, actual map[string]Value,
	equal func(Value, Value) bool,
	options CompareOptions,
	note func(object, format string, args ...any),
) {
	var missing Value
	for _, name := range sortedKeys(expected) {
		captured, ok := actual[name]
		if !ok {
			note(kind+" "+name, "%s %s is missing", kind, name)
			continue
		}
		if !options.Messages {
			continue
		}
		switch {
		case expected[name] == missing:
			note(kind+" "+name, "%s %s was not captured", kind, name)
		case captured == missing:
			note(kind+" "+name, "%s %s could not be read from the target", kind, name)
		case !equal(expected[name], captured):
			note(kind+" "+name, "%s %s differs", kind, name)
		}
	}
	for _, name := range sortedKeys(actual) {
		if _, ok := expected[name]; !ok {
			note(kind+" "+name, "%s %s is not in the snapshot", kind, name)
		}
	}
}

// compareRead reports the named objects one side does not hold and those
// whose one-line description differs.
//
// The description of an object whose read failed is empty, and the object
// is reported as unread: nothing then vouches for what the gateway holds
// under its name. A side that could not list its objects names none of
// them and says nothing of those the other side holds.
func compareRead(
	kind string,
	expected, actual map[string]string,
	note func(object, format string, args ...any),
) {
	for _, name := range sortedKeys(expected) {
		description, named := actual[name]
		switch {
		case !named:
			if actual != nil {
				note(kind+" "+name, "%s %s is missing", kind, name)
			}
		case expected[name] == "":
			note(kind+" "+name, "%s %s was not captured", kind, name)
		case description == "":
			note(kind+" "+name, "%s %s could not be read from the target", kind, name)
		case description != expected[name]:
			note(kind+" "+name, "%s %s differs: snapshot %s, target %s", kind, name, expected[name], description)
		}
	}
	if expected == nil {
		return
	}
	for _, name := range sortedKeys(actual) {
		if _, named := expected[name]; !named {
			note(kind+" "+name, "%s %s is not in the snapshot", kind, name)
		}
	}
}

func sortedKeys[Value any](objects map[string]Value) []string {
	keys := make([]string, 0, len(objects))
	for key := range objects {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// indexConfigs includes every published config and leaves a nil entry
// for each one the capture missed.
func indexConfigs(snapshot *Snapshot) map[string]*Config {
	configs := map[string]*Config{}
	for info := range snapshot.Instance.AllCpConfigs() {
		configs[string(info.Type())+"/"+string(info.Name())] = nil
	}
	return indexCaptured(configs, snapshot.Configs)
}

// indexCaptured pairs registry entries with successful reads, leaving
// missing captures visible to both verification and replay.
func indexCaptured(configs map[string]*Config, captured []Config) map[string]*Config {
	for idx := range captured {
		config := &captured[idx]
		key := config.Type + "/" + config.Name
		if _, ok := configs[key]; ok && (config.Response != nil || config.Binary != nil) {
			configs[key] = config
		}
	}
	return configs
}

func equalConfig(left, right *Config) bool {
	if left.Binary != nil {
		return right.Binary != nil && left.Binary.Equal(right.Binary)
	}
	return right.Binary == nil && proto.Equal(canonicalConfig(left.Response), canonicalConfig(right.Response))
}

// canonicalConfig returns the read of a config of multipoint labels with
// its rules grouped by prefix: the module expands the prefixes out of a
// map, so two reads of one configuration may spell them in another order.
// The nexthops of a prefix keep the order of the read among themselves,
// which the dataplane selects by. A read the capture missed is returned as
// it is.
func canonicalConfig(message proto.Message) proto.Message {
	response, ok := message.(*routemplspb.ShowConfigResponse)
	if !ok {
		return message
	}
	sorted := proto.Clone(response).(*routemplspb.ShowConfigResponse)
	slices.SortStableFunc(sorted.Rules, func(left, right *routemplspb.Rule) int {
		return strings.Compare(left.GetPrefix().String(), right.GetPrefix().String())
	})
	return sorted
}

// indexFunctions names every function the registry holds, beside the
// message its read returned where the capture holds one.
func indexFunctions(snapshot *Snapshot) map[string]*ynfb.Function {
	functions := map[string]*ynfb.Function{}
	for info := range snapshot.Instance.AllFunctions() {
		functions[string(info.Name())] = nil
	}
	for _, request := range snapshot.Functions {
		function := request.Function(nil)
		name := string(function.Id(nil).Name())
		if _, ok := functions[name]; ok {
			functions[name] = function
		}
	}
	return functions
}

// indexPipelines names every pipeline the registry holds, beside the
// message its read returned where the capture holds one.
func indexPipelines(snapshot *Snapshot) map[string]*ynfb.Pipeline {
	pipelines := map[string]*ynfb.Pipeline{}
	for info := range snapshot.Instance.AllPipelines() {
		pipelines[string(info.Name())] = nil
	}
	for _, request := range snapshot.Pipelines {
		pipeline := request.Pipeline(nil)
		name := string(pipeline.Id(nil).Name())
		if _, ok := pipelines[name]; ok {
			pipelines[name] = pipeline
		}
	}
	return pipelines
}

// devicesInBoth names the devices the instances of both snapshots hold,
// by type and name.
func devicesInBoth(expected, actual *Snapshot) map[string]bool {
	held := map[string]bool{}
	for info := range actual.Instance.AllDevices() {
		held[string(info.Type())+"/"+string(info.Name())] = true
	}
	both := map[string]bool{}
	for info := range expected.Instance.AllDevices() {
		if key := string(info.Type()) + "/" + string(info.Name()); held[key] {
			both[key] = true
		}
	}
	return both
}

// indexDeviceMessages optionally limits comparison to devices present in
// both registries. A missing device is reported by its bindings.
func indexDeviceMessages(snapshot *Snapshot, devices map[string]bool) map[string]*Config {
	messages := map[string]*Config{}
	for info := range snapshot.Instance.AllDevices() {
		deviceType, name := string(info.Type()), string(info.Name())
		key := deviceType + "/" + name
		if _, known := deviceKinds[deviceType]; known && (devices == nil || devices[key]) {
			messages[key] = nil
		}
	}
	return indexCaptured(messages, snapshot.Devices)
}

// indexFrames holds the frames each generator returned, by device and for
// the devices given alone; the capture holds none for a generator whose
// frames it missed.
func indexFrames(snapshot *Snapshot, devices map[string]bool) map[string]*trafgenfb.ShowPacketsResponse {
	messages := map[string]*trafgenfb.ShowPacketsResponse{}
	for info := range snapshot.Instance.AllDevices() {
		deviceType, name := string(info.Type()), string(info.Name())
		key := deviceType + "/" + name
		if deviceType == "trafgen" && devices[key] {
			messages[key] = snapshot.Frames[name]
		}
	}
	return messages
}

// indexMaps describes each map the capture named by its kind and, with
// messages on, by the sizing its statistics return, which is what a
// replay recreates. The worker count and the stash size are not read back
// and the rest of the statistics change with the traffic. The description
// is empty where the read failed. Nil when the capture could not list the
// maps: it then names none, whatever the gateway holds.
func indexMaps(snapshot *Snapshot, sized bool) map[string]string {
	if !listed(snapshot, ClassMaps) {
		return nil
	}
	maps := map[string]string{}
	for _, captured := range snapshot.Maps {
		description := captured.Kind.String()
		if sized && captured.Stats != nil {
			description = fmt.Sprintf("%s/%d/%d", description,
				captured.Stats.GetStats().GetIndexSize(), captured.Stats.GetStats().GetExtraBucketCount())
		}
		maps[captured.Name] = description
	}
	for name := range unread(snapshot, KindMap) {
		maps[name] = ""
	}
	return maps
}

// indexRings describes each ring the capture named by its capacity and
// its publish batch. The description is empty where the read failed. Nil
// when the capture could not list the rings.
func indexRings(snapshot *Snapshot) map[string]string {
	if !listed(snapshot, ClassRings) {
		return nil
	}
	rings := map[string]string{}
	for _, captured := range snapshot.Rings {
		rings[captured.GetName()] = fmt.Sprintf("%d/%d", captured.GetCapacity(), captured.GetPublishBatch())
	}
	for name := range unread(snapshot, KindRing) {
		rings[name] = ""
	}
	return rings
}

// unread names the objects of a kind whose read the capture missed, as
// the manifest records them one by one. A listing it missed names no
// object.
func unread(snapshot *Snapshot, kind string) map[string]bool {
	names := map[string]bool{}
	for _, entry := range snapshot.Manifest.Files {
		if entry.Kind == kind && entry.Name != "" && entry.Error != "" {
			names[entry.Name] = true
		}
	}
	return names
}

// listed reports whether the capture could list a class of objects.
func listed(snapshot *Snapshot, class string) bool {
	for _, miss := range snapshot.ListingMisses {
		if miss.Class == class {
			return false
		}
	}
	return true
}

// indexDevices describes every device by its type and pipeline bindings,
// which is what a replay restores; the registry index is the target's own.
func indexDevices(snapshot *Snapshot) map[string]string {
	devices := map[string]string{}
	for info := range snapshot.Instance.AllDevices() {
		devices[string(info.Type())+"/"+string(info.Name())] = describeBindings(info)
	}
	return devices
}

func describeBindings(info ynfb.DeviceInfo) string {
	return fmt.Sprintf(
		"in [%s] out [%s]",
		describePipelines(info.AllInputPipelines()),
		describePipelines(info.AllOutputPipelines()),
	)
}

func describePipelines(pipelines iter.Seq[ynfb.DevicePipelineInfo]) string {
	var names []string
	for pipeline := range pipelines {
		names = append(names, fmt.Sprintf("%s:%d", pipeline.Name(), pipeline.Weight()))
	}
	return strings.Join(names, ", ")
}
