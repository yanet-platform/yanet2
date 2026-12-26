// Package yanetsnap captures the runtime configuration a YANET gateway
// serves and replays it onto another gateway.
//
// A manifest names each object's file. Protobuf responses are stored as
// JSON and FlatBuffers responses keep their original wire image. Replay
// derives each write from the captured read.
package yanetsnap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	trafgenpb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenpb/v1"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
	ringpb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringpb/v1"
)

// The classes of objects a capture lists before it reads their objects
// one by one.
const (
	// ClassMaps is the class of the fwstate maps.
	ClassMaps = "fwstate maps"
	// ClassRings is the class of the rings.
	ClassRings = "rings"
)

// Format is the layout revision a manifest carries.
const Format = 1

// ManifestName is the file that completes a snapshot directory.
const ManifestName = "manifest.json"

// The sections of a snapshot. Whole-instance reads sit at its root, the
// others sort their files into a directory per section and per object
// type.
const (
	KindInstance = "instance"
	KindDevices  = "devices"
	KindServices = "services"
	KindWorkers  = "workers"
	KindPorts    = "ports"

	KindConfig   = "config"
	KindFunction = "function"
	KindPipeline = "pipeline"
	KindDevice   = "device"
	// KindFrames is the frames a traffic generator holds.
	KindFrames = "frames"
	KindMap    = "fwstatemap"
	KindRing   = "ring"
)

// The replay passes of a snapshot, in the order they run: an object has to
// exist before a config links it, a config before a function names it, a
// function before a pipeline lists it and a pipeline before a device
// binds it.
const (
	SectionMaps      = "maps"
	SectionRings     = "rings"
	SectionConfigs   = "configs"
	SectionFunctions = "functions"
	SectionPipelines = "pipelines"
	SectionDevices   = "devices"
)

// Sections lists every replay pass in the order it runs.
var Sections = []string{
	SectionMaps,
	SectionRings,
	SectionConfigs,
	SectionFunctions,
	SectionPipelines,
	SectionDevices,
}

// Entry describes one captured message of a snapshot.
type Entry struct {
	// Path locates the message below the snapshot directory.
	Path string `json:"path"`
	// Kind names the section the object belongs to.
	Kind string `json:"kind"`
	// Type is the registry type of the object; empty for a whole-instance read.
	Type string `json:"type,omitempty"`
	// Name is the name of the object; empty for a whole-instance read.
	Name string `json:"name,omitempty"`
	// Service and Method name the RPC that produced the message.
	Service string `json:"service,omitempty"`
	Method  string `json:"method,omitempty"`
	// Attributes carry facts no read returns as a message, such as the
	// kind of tables a map holds.
	Attributes map[string]string `json:"attributes,omitempty"`
	// Error says why the message is missing; the file does not exist then.
	Error string `json:"error,omitempty"`
}

// Manifest is written last and names everything a snapshot holds.
type Manifest struct {
	Format    int       `json:"format"`
	CreatedAt time.Time `json:"created_at"`
	// Endpoint is the gateway the snapshot was captured from.
	Endpoint string `json:"endpoint"`
	Tool     string `json:"tool"`
	// Complete reports that every message was captured.
	Complete bool    `json:"complete"`
	Files    []Entry `json:"files"`
}

// Config holds a captured module or device configuration.
type Config struct {
	Type string
	Name string
	// Exactly one of the protobuf response and the verified binary
	// configuration is present.
	Response proto.Message
	Binary   BinaryConfig
}

// Frames are the frames a generator holds, with the message its read
// returned.
type Frames struct {
	Type string
	Name string
	// Response is the read of the frames, whole or empty; nil when the
	// capture missed them.
	Response proto.Message
}

// Map is one fwstate-map object.
type Map struct {
	Name string
	Kind fwstatemappb.Kind
	// Stats is nil when the statistics of the map were not captured.
	Stats *fwstatemappb.GetMapStatsResponse
}

// Snapshot is a loaded snapshot directory.
type Snapshot struct {
	Dir      string
	Manifest Manifest
	// Instance is the registry view: modules, configs, functions,
	// pipelines, agents and devices.
	Instance *ynfb.InstanceInfo
	// Workers is nil when the worker counters were not captured.
	Workers *ynfb.WorkerCountersResponse
	Configs []Config
	// Keep the replay order and contracts selected at load time.
	modules Modules
	// Functions and Pipelines follow the instance registry order.
	Functions []*ynfb.UpdateFunctionRequest
	Pipelines []*ynfb.UpdatePipelineRequest
	Devices   []Config
	Frames    []Frames
	Maps      []Map
	Rings     []*ringpb.RingInfo
	// Issues lists every object the capture missed, in the order the
	// manifest records them.
	Issues []string
	// ListingMisses are the classes of objects the capture could not list.
	ListingMisses []ListingMiss
}

// ListingMiss is a class of objects the capture could not list.
type ListingMiss struct {
	// Class names the objects, such as the fwstate maps.
	Class string
	// Reason says why the gateway did not list them.
	Reason string
}

// toolName is what a manifest records as its producer.
const toolName = "yanet-snapshot"

// NewWriter creates a snapshot directory. A directory that holds
// something already is refused: two captures are never mixed in one, and
// a capture is never written over another.
func NewWriter(path, endpoint string) (*Writer, error) {
	if entries, err := os.ReadDir(path); err == nil && len(entries) > 0 {
		return nil, fmt.Errorf("snapshot directory %s is not empty", path)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		return nil, fmt.Errorf("create snapshot directory %s: %w", path, err)
	}
	return &Writer{dir: path, manifest: Manifest{
		Format:    Format,
		CreatedAt: time.Now().UTC(),
		Endpoint:  endpoint,
		Tool:      toolName,
	}}, nil
}

// Writer captures messages into a snapshot directory.
type Writer struct {
	// Compact writes each JSON document as one line.
	Compact bool

	dir      string
	manifest Manifest
	// written are the paths of the files captured so far: no two objects
	// of a snapshot share one.
	written map[string]bool
}

// Capture stores a protobuf response only when its JSON representation
// reads back as the same message.
func (m *Writer) Capture(entry Entry, message proto.Message) error {
	encode := Encode
	if m.Compact {
		encode = EncodeCompact
	}
	encoded, err := encode(message)
	if err == nil {
		err = checkEncoded(encoded, message)
	}
	if err != nil {
		return fmt.Errorf("%s %s: encode: %w", entry.Kind, describe(entry), err)
	}
	if err := m.store(entry, append(encoded, '\n')); err != nil {
		return fmt.Errorf("%s %s: %w", entry.Kind, describe(entry), err)
	}
	return nil
}

// Fail records that the object of an entry was not captured and why, in
// place of its file.
func (m *Writer) Fail(entry Entry, err error) {
	entry.Error = err.Error()
	m.manifest.Files = append(m.manifest.Files, entry)
}

// Read reads one message and stores it, or records why it could not.
//
// Whatever keeps the object out of the snapshot, a read that failed or a
// message no document holds, the manifest names the object and the reason,
// so a replay never takes the snapshot for complete.
func (m *Writer) Read(
	ctx context.Context,
	entry Entry,
	read func(context.Context) (proto.Message, error),
) (proto.Message, error) {
	message, err := read(ctx)
	if err != nil {
		err = fmt.Errorf("%s %s: %s", entry.Kind, describe(entry), describeError(err))
		m.Fail(entry, err)
		return nil, err
	}
	if err := m.Capture(entry, message); err != nil {
		m.Fail(entry, err)
		return nil, err
	}
	return message, nil
}

// store records an entry only after the complete file is in place.
func (m *Writer) store(entry Entry, encoded []byte) error {
	if m.written[entry.Path] {
		return fmt.Errorf("%s is the file of an object captured before", entry.Path)
	}
	path := filepath.Join(m.dir, entry.Path)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	// The file is renamed into place, so an interrupted capture leaves no
	// half-written message behind.
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, encoded, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", entry.Path, err)
	}
	if err := os.Rename(temporary, path); err != nil {
		return fmt.Errorf("write %s: %w", entry.Path, err)
	}
	if m.written == nil {
		m.written = map[string]bool{}
	}
	m.written[entry.Path] = true
	m.manifest.Files = append(m.manifest.Files, entry)
	return nil
}

// Finish writes the manifest and reports it.
func (m *Writer) Finish() (*Manifest, error) {
	m.manifest.Complete = true
	for _, entry := range m.manifest.Files {
		if entry.Error != "" {
			m.manifest.Complete = false
			break
		}
	}
	encoded, err := json.MarshalIndent(&m.manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode manifest: %w", err)
	}
	path := filepath.Join(m.dir, ManifestName)
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, append(encoded, '\n'), 0o644); err != nil {
		return nil, fmt.Errorf("write manifest: %w", err)
	}
	if err := os.Rename(temporary, path); err != nil {
		return nil, fmt.Errorf("write manifest: %w", err)
	}
	return &m.manifest, nil
}

// ObjectPath locates a named object in a snapshot of the built-in modules.
func ObjectPath(kind, objectType, name string) string {
	return moduleKinds.ObjectPath(kind, objectType, name)
}

// ObjectPath chooses the file extension from the registered module type.
func (m Modules) ObjectPath(kind, objectType, name string) string {
	extension := ".json"
	if kind == KindFunction || kind == KindPipeline ||
		kind == KindConfig && m[objectType].FlatBuffers != nil ||
		kind == KindDevice && deviceKinds[objectType].FlatBuffers != nil {
		extension = ".fb"
	}
	directory := sectionDirectory(kind)
	if objectType != "" {
		directory = filepath.Join(directory, escapeName(objectType))
	}
	return filepath.ToSlash(filepath.Join(directory, escapeName(name)+extension))
}

func sectionDirectory(kind string) string {
	switch kind {
	case KindConfig:
		return "configs"
	case KindFunction:
		return "functions"
	case KindPipeline:
		return "pipelines"
	case KindDevice:
		return "devices"
	case KindFrames:
		return "frames"
	case KindMap, KindRing:
		return "objects"
	}
	return kind
}

// escapeName makes an object name a file name.
//
// Device names hold colons and function names colons and equals signs, so
// those stay. Any other byte outside letters, digits and the punctuation
// of names becomes an underscore, and a name that had to change carries a
// digest of itself. A name that ends the way such an escape does, with a
// dash and eight hex digits, carries one too: no name is then the file
// name of another, whatever a gateway allows in a name.
func escapeName(name string) string {
	var builder strings.Builder
	changed := false
	for idx := 0; idx < len(name); idx++ {
		character := name[idx]
		switch {
		case character >= 'a' && character <= 'z',
			character >= 'A' && character <= 'Z',
			character >= '0' && character <= '9',
			strings.IndexByte(".:@_-=", character) >= 0:
			builder.WriteByte(character)
		default:
			builder.WriteByte('_')
			changed = true
		}
	}
	escaped := builder.String()
	if escaped == "" || escaped == "." || escaped == ".." {
		escaped, changed = "_", true
	}
	if changed || looksEscaped(escaped) {
		digest := sha256.Sum256([]byte(name))
		escaped += "-" + hex.EncodeToString(digest[:4])
	}
	return escaped
}

// looksEscaped reports whether a name ends the way the escape of a name
// does: with a dash and the first eight digits of a digest.
func looksEscaped(name string) bool {
	const digits = "0123456789abcdef"

	if len(name) < 9 || name[len(name)-9] != '-' {
		return false
	}
	for idx := len(name) - 8; idx < len(name); idx++ {
		if strings.IndexByte(digits, name[idx]) < 0 {
			return false
		}
	}
	return true
}

// Load reads a snapshot directory.
//
// A snapshot whose manifest is missing or of another format is refused.
// The objects the capture missed are listed as issues instead of failing
// the load, so a partly captured snapshot can still be inspected.
func Load(path string) (*Snapshot, error) {
	return load(path, moduleKinds)
}

// Load decodes each config with the module's registered format.
func (m Modules) Load(path string) (*Snapshot, error) {
	return load(path, maps.Clone(m))
}

func load(path string, modules Modules) (*Snapshot, error) {
	raw, err := os.ReadFile(filepath.Join(path, ManifestName))
	if err != nil {
		return nil, fmt.Errorf("read snapshot %s: %w", path, err)
	}
	var manifest Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, fmt.Errorf("snapshot %s has no readable manifest: %w", path, err)
	}
	if manifest.Format != Format {
		return nil, fmt.Errorf("snapshot %s has format %d, this tool reads format %d", path, manifest.Format, Format)
	}

	m := &Snapshot{Dir: path, Manifest: manifest, modules: modules}
	for _, entry := range manifest.Files {
		if entry.Error != "" {
			m.Issues = append(m.Issues, entry.Error)
			if class := entry.Attributes["class"]; class != "" {
				m.ListingMisses = append(m.ListingMisses, ListingMiss{
					Class:  class,
					Reason: strings.TrimPrefix(entry.Error, class+": "),
				})
			}
			continue
		}
		if recordView(entry.Kind) {
			continue
		}
		if err := m.load(entry); err != nil {
			return nil, err
		}
	}
	if m.Instance == nil {
		return nil, fmt.Errorf("snapshot %s holds no instance description", path)
	}
	return m, nil
}

// recordView reports whether a kind is that of a registry view a capture
// keeps as a record beside the instance description, which already holds
// what a replay needs of the devices and the services.
func recordView(kind string) bool {
	return kind == KindDevices || kind == KindServices
}

// Missed reports what the capture missed of the configuration: an object
// a replay writes, or a class of them it could not list. The registry
// views of the devices and the services are left out: a capture keeps
// them as a record, and no replay reads them.
func (m *Snapshot) Missed() []string {
	var missed []string
	for _, entry := range m.Manifest.Files {
		if entry.Error != "" && !recordView(entry.Kind) {
			missed = append(missed, entry.Error)
		}
	}
	return missed
}

// readBinary checks which RPC produced the file before decoding its root.
func (m *Snapshot) readBinary(entry Entry, service, method string) ([]byte, error) {
	if entry.Service != service || entry.Method != method {
		return nil, fmt.Errorf("%s: unexpected RPC %s/%s", entry.Path, entry.Service, entry.Method)
	}
	data, err := os.ReadFile(filepath.Join(m.Dir, entry.Path))
	if err != nil {
		return nil, fmt.Errorf("read snapshot file: %w", err)
	}
	return data, nil
}

func (m *Snapshot) load(entry Entry) error {
	if entry.Kind == KindInstance {
		data, err := m.readBinary(entry, ynfb.InspectService_ServiceDesc.ServiceName, "Inspect")
		if err != nil {
			return err
		}
		var response ynfb.InspectResponse
		if !response.InitFlatBuffer(data) {
			return fmt.Errorf("decode %s: invalid Inspect FlatBuffer", entry.Path)
		}
		m.Instance = response.InstanceInfo(nil)
		if m.Instance == nil {
			return fmt.Errorf("%s: missing instance description", entry.Path)
		}
		return nil
	}
	if entry.Kind == KindFunction {
		data, err := m.readBinary(entry, ynfb.FunctionService_ServiceDesc.ServiceName, "Get")
		if err != nil {
			return err
		}
		// The read response and update request share the same envelope.
		// Verify once against the layout replay will send.
		var request ynfb.UpdateFunctionRequest
		if !request.InitFlatBuffer(data) {
			return fmt.Errorf("decode %s: invalid function FlatBuffer", entry.Path)
		}
		if err := request.Validate(); err != nil {
			return fmt.Errorf("decode %s: %w", entry.Path, err)
		}
		if name := string(request.Function(nil).Id(nil).Name()); name != entry.Name {
			return fmt.Errorf("%s: file contains function %q, expected %q", entry.Path, name, entry.Name)
		}
		m.Functions = append(m.Functions, &request)
		return nil
	}
	if entry.Kind == KindWorkers {
		data, err := m.readBinary(entry, ynfb.CountersService_ServiceDesc.ServiceName, "Workers")
		if err != nil {
			return err
		}
		var response ynfb.WorkerCountersResponse
		if !response.InitFlatBuffer(data) {
			return fmt.Errorf("decode %s: invalid Workers FlatBuffer", entry.Path)
		}
		m.Workers = &response
		return nil
	}
	if entry.Kind == KindPipeline {
		data, err := m.readBinary(entry, ynfb.PipelineService_ServiceDesc.ServiceName, "Get")
		if err != nil {
			return err
		}
		// Read and update have identical layouts. Verify the stored bytes
		// against the request that replay sends unchanged.
		var request ynfb.UpdatePipelineRequest
		if !request.InitFlatBuffer(data) {
			return fmt.Errorf("decode %s: invalid pipeline FlatBuffer", entry.Path)
		}
		if err := request.Validate(); err != nil {
			return fmt.Errorf("decode %s: %w", entry.Path, err)
		}
		if name := string(request.Pipeline(nil).Id(nil).Name()); name != entry.Name {
			return fmt.Errorf("%s: file contains pipeline %q, expected %q", entry.Path, name, entry.Name)
		}
		m.Pipelines = append(m.Pipelines, &request)
		return nil
	}
	if kind := m.modules[entry.Type]; entry.Kind == KindConfig && kind.FlatBuffers != nil {
		return m.loadConfig(entry, kind.Service, "ShowConfig", kind.FlatBuffers)
	}
	if kind := deviceKinds[entry.Type]; entry.Kind == KindDevice && kind.FlatBuffers != nil {
		return m.loadConfig(entry, deviceServiceName(entry.Type), "ShowDevice", kind.FlatBuffers)
	}
	message, err := readMessage(filepath.Join(m.Dir, entry.Path), newMessage(entry, m.modules))
	if err != nil {
		return err
	}
	switch typed := message.(type) {
	case *fwstatemappb.GetMapStatsResponse:
		kind, ok := attributeKind(entry)
		if !ok {
			return fmt.Errorf("%s: the manifest names no kind of table", entry.Path)
		}
		m.Maps = append(m.Maps, Map{Name: entry.Name, Kind: kind, Stats: typed})
	case *ringpb.ShowRingResponse:
		m.Rings = append(m.Rings, typed.GetRing())
	case *trafgenpb.ShowPacketsResponse:
		m.Frames = append(m.Frames, Frames{Type: entry.Type, Name: entry.Name, Response: typed})
	default:
		switch entry.Kind {
		case KindConfig:
			m.Configs = append(m.Configs, Config{Type: entry.Type, Name: entry.Name, Response: message})
		case KindDevice:
			m.Devices = append(m.Devices, Config{Type: entry.Type, Name: entry.Name, Response: message})
		}
	}
	return nil
}

func (m *Snapshot) loadConfig(
	entry Entry, service, method string, codec FlatBuffersModule,
) error {
	data, err := m.readBinary(entry, service, method)
	if err != nil {
		return err
	}
	config, err := codec.Load(entry.Name, data)
	if err != nil {
		return fmt.Errorf("decode %s: %w", entry.Path, err)
	}
	captured := Config{Type: entry.Type, Name: entry.Name, Binary: config}
	if entry.Kind == KindDevice {
		m.Devices = append(m.Devices, captured)
	} else {
		m.Configs = append(m.Configs, captured)
	}
	return nil
}

// newMessage returns the empty message an entry holds.
func newMessage(entry Entry, modules Modules) proto.Message {
	switch entry.Kind {
	case KindMap:
		return &fwstatemappb.GetMapStatsResponse{}
	case KindRing:
		return &ringpb.ShowRingResponse{}
	case KindConfig:
		if kind, ok := modules[entry.Type]; ok && kind.NewRead != nil {
			return kind.NewRead()
		}
	case KindDevice:
		if kind, ok := deviceKinds[entry.Type]; ok && kind.NewRead != nil {
			return kind.NewRead()
		}
	case KindFrames:
		if kind, ok := deviceKinds[entry.Type]; ok && kind.NewFrames != nil {
			return kind.NewFrames()
		}
	}
	return nil
}

// readMessage decodes the message stored at path into target and returns
// it.
//
// A field this build does not know fails the read: the snapshot came from
// a newer gateway, and replaying it silently without that field would
// publish something else than what was captured.
func readMessage(path string, target proto.Message) (proto.Message, error) {
	if target == nil {
		return nil, fmt.Errorf("%s: a message this tool has no type for", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read snapshot file: %w", err)
	}
	if err := Decode(raw, target); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return target, nil
}

// attributeKind returns the kind of tables a manifest entry recorded, by
// the name the capture spelled it with; a kind this build does not declare
// reads as none.
func attributeKind(entry Entry) (fwstatemappb.Kind, bool) {
	number, ok := fwstatemappb.Kind_value[entry.Attributes["kind"]]
	return fwstatemappb.Kind(number), ok
}

func describe(entry Entry) string {
	switch {
	case entry.Type != "" && entry.Name != "":
		return entry.Type + "/" + entry.Name
	case entry.Name != "":
		return entry.Name
	case entry.Type != "":
		return entry.Type
	}
	return entry.Path
}

// ConfigResponse returns the protobuf response of one module configuration.
func (m *Snapshot) ConfigResponse(moduleType, name string) proto.Message {
	for _, config := range m.Configs {
		if config.Type == moduleType && config.Name == name {
			return config.Response
		}
	}
	return nil
}

// FramesResponse returns the read response of the frames of one generator,
// or nil when the capture holds none for it.
func (m *Snapshot) FramesResponse(deviceType, name string) proto.Message {
	for _, frames := range m.Frames {
		if frames.Type == deviceType && frames.Name == name {
			return frames.Response
		}
	}
	return nil
}

// FramesMissed reports why the capture holds no frames of a generator.
func (m *Snapshot) FramesMissed(deviceType, name string) string {
	for _, entry := range m.Manifest.Files {
		if entry.Kind == KindFrames && entry.Type == deviceType && entry.Name == name {
			return entry.Error
		}
	}
	return ""
}

// DeviceResponse returns the protobuf response of a device captured as JSON.
func (m *Snapshot) DeviceResponse(deviceType, name string) proto.Message {
	for _, device := range m.Devices {
		if device.Type == deviceType && device.Name == name {
			return device.Response
		}
	}
	return nil
}
