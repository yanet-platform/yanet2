//go:build sdk_rust_fixtures && linux && (amd64 || arm64)

package sdkfixture

import (
	"fmt"
	"net"
	"net/netip"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// assignType is the dataplane module an assign configuration configures.
const assignType = "assign"

// trafficValues is the count of values of a traffic counter: packets and
// bytes.
const trafficValues = 2

// protoDomain is the domain of the protocol line: a byte.
const protoDomain = 0x100

// AssignFamily is the family of the packets an assign rule matches.
type AssignFamily uint8

const (
	// AssignAny matches packets of either family by protocol and port.
	AssignAny AssignFamily = iota
	// AssignIPv4 matches IPv4 packets.
	AssignIPv4
	// AssignIPv6 matches IPv6 packets.
	AssignIPv6
)

// AssignRule is a rule of an assign configuration.
type AssignRule struct {
	Family AssignFamily
	// Src and Dst are the networks of the rule's family the source and the
	// destination address are in; none matches every address. A rule of
	// either family has its networks not read.
	Src, Dst []netip.Prefix
	// Protos and Ports are the protocols and the destination ports; none
	// matches every value.
	Protos []classify.LineRange
	Ports  []classify.PortRange
	// Pass passes the packets the rule is the first match of; otherwise
	// it drops them.
	Pass bool
	// Counter names the counter of the rule's packets.
	Counter string
}

// transport is the joint of the protocol and the destination port.
type transport = JoinLineAttrPortAttr

// joint is a joint node as its parts: its value table and the boxes of
// its left and its right input.
type joint[L, R any] struct {
	Table *layout.ValueTable
	Left  *shm.Ptr[L]
	Right *shm.Ptr[R]
}

// rulesNode is a family's rules node as its parts: its rule table and the
// boxes of the joint of the networks and of the transport.
type rulesNode[J any] struct {
	Table     *layout.RuleTable
	Nets      *shm.Ptr[J]
	Transport *shm.Ptr[transport]
}

// family is a family's classifier as the builds see it: the parts of its
// rules node R and its networks' joint J of attributes N, the compile of
// one side's networks and the free of an attribute.
type family[N, R, J any] struct {
	Prefix  string
	Rules   func(node *R) rulesNode[J]
	Nets    func(node *J) joint[N, N]
	Compile func(
		attr *N,
		rules []AssignRule,
		members []bool,
		side func(AssignRule) []netip.Prefix,
		context *layout.MemoryContext,
		name string,
	) (*classify.Stage, error)
	Free func(attr *N)
}

// assignV4 and assignV6 are the classifiers of the IPv4 and the IPv6
// rules.
var (
	assignV4 = family[layout.ClassifyAttrNet4, RulesJoinNet4AttrNet4AttrJoinLineAttrPortAttr, JoinNet4AttrNet4Attr]{
		Prefix: "assign v4",
		Rules: func(node *RulesJoinNet4AttrNet4AttrJoinLineAttrPortAttr) rulesNode[JoinNet4AttrNet4Attr] {
			return rulesNode[JoinNet4AttrNet4Attr]{Table: &node.Table, Nets: &node.Left.Ptr, Transport: &node.Right.Ptr}
		},
		Nets: func(node *JoinNet4AttrNet4Attr) joint[layout.ClassifyAttrNet4, layout.ClassifyAttrNet4] {
			return joint[layout.ClassifyAttrNet4, layout.ClassifyAttrNet4]{Table: &node.Table, Left: &node.Left.Ptr, Right: &node.Right.Ptr}
		},
		Compile: compileNet4,
		Free:    classify.FreeNet4,
	}
	assignV6 = family[layout.ClassifyAttrNet6, RulesJoinNet6AttrNet6AttrJoinLineAttrPortAttr, JoinNet6AttrNet6Attr]{
		Prefix: "assign v6",
		Rules: func(node *RulesJoinNet6AttrNet6AttrJoinLineAttrPortAttr) rulesNode[JoinNet6AttrNet6Attr] {
			return rulesNode[JoinNet6AttrNet6Attr]{Table: &node.Table, Nets: &node.Left.Ptr, Transport: &node.Right.Ptr}
		},
		Nets: func(node *JoinNet6AttrNet6Attr) joint[layout.ClassifyAttrNet6, layout.ClassifyAttrNet6] {
			return joint[layout.ClassifyAttrNet6, layout.ClassifyAttrNet6]{Table: &node.Table, Left: &node.Left.Ptr, Right: &node.Right.Ptr}
		},
		Compile: compileNet6,
		Free:    classify.FreeNet6,
	}
)

// transportJoint returns the parts of the joint of the protocol and the
// port.
func transportJoint(node *transport) joint[layout.ClassifyAttrLine, layout.ClassifyAttrPort] {
	return joint[layout.ClassifyAttrLine, layout.ClassifyAttrPort]{Table: &node.Table, Left: &node.Left.Ptr, Right: &node.Right.Ptr}
}

// NewAssignConfig builds an assign configuration named name in the
// agent's memory, as the SDK's build of the fixture's assign module
// does: a classifier tree of each family's rules, one of the rules of
// either family, and an action with a counter per rule.
//
// A name its field cannot hold, a rule of an unknown family and a range
// that ends before it starts are refused before anything is allocated; a
// network of another family than its rule's, as its compile meets it.
// Nodes are allocated parent first, so a failure frees what the build
// took through the configuration's own free; an exhausted agent fails
// with the allocator's out-of-memory error.
func NewAssignConfig(owner *agent.Agent, name string, rules []AssignRule) (*layout.CpModule, error) {
	for idx, rule := range rules {
		if err := checkAssignRule(rule); err != nil {
			return nil, fmt.Errorf("rule %d of assign module %q: %w", idx, name, err)
		}
	}
	build := func(config *moduleBlock[AssignConfig]) error {
		return buildAssign(config, rules)
	}
	return newModule(owner, assignType, name, build, destroyAssign)
}

// FreeAssignConfig frees an assign configuration no generation holds.
//
// One a generation holds is refused as still referenced, and nothing is
// freed.
func FreeAssignConfig(module *layout.CpModule) error {
	return freeModule(module, destroyAssign)
}

// checkAssignRule refuses a rule of an unknown family, and a range that
// ends before it starts, which the SDK's input views refuse and the
// compiles would read as matching nothing.
func checkAssignRule(rule AssignRule) error {
	if rule.Family > AssignIPv6 {
		return fmt.Errorf("unknown family %d: %w", rule.Family, classify.ErrInvalidRule)
	}
	for _, lines := range rule.Protos {
		if lines.From > lines.To {
			return fmt.Errorf("protocols %d-%d: %w", lines.From, lines.To, classify.ErrInvalidRule)
		}
	}
	for _, ports := range rule.Ports {
		if ports.From > ports.To {
			return fmt.Errorf("ports %d-%d: %w", ports.From, ports.To, classify.ErrInvalidRule)
		}
	}
	return nil
}

// buildAssign builds the body: the classifiers, then the actions.
func buildAssign(config *moduleBlock[AssignConfig], rules []AssignRule) error {
	context := &config.Header.Entity.MemoryContext
	body := &config.Body
	if err := buildClassifiers(context, body, rules); err != nil {
		return err
	}
	actions, err := newSlice(context, &body.Actions.Ptr, &body.Actions.Len, uint64(len(rules)))
	if err != nil {
		return fmt.Errorf("actions: %w", err)
	}
	for idx, rule := range rules {
		id, err := cpconfig.RegisterCounter(&config.Header.CounterRegistry, rule.Counter, trafficValues)
		if err != nil {
			return fmt.Errorf("counter of rule %d: %w", idx, err)
		}
		actions[idx] = Action{Counter: CounterTraffic{Id: id}}
		if rule.Pass {
			actions[idx].Pass = 1
		}
	}
	return nil
}

// BuildAssignClassifiers builds the classifiers of an assign body from
// the context's memory, as NewAssignConfig does: those of IPv4, IPv6 and
// either family, the actions left to the caller.
//
// Rules are refused as NewAssignConfig refuses them, before anything is
// allocated. Nodes are allocated parent first, so a failure leaves what
// the build took reachable from the body.
func BuildAssignClassifiers(context *layout.MemoryContext, body *AssignConfig, rules []AssignRule) error {
	for idx, rule := range rules {
		if err := checkAssignRule(rule); err != nil {
			return fmt.Errorf("rule %d: %w", idx, err)
		}
	}
	return buildClassifiers(context, body, rules)
}

// buildClassifiers builds the classifiers of IPv4, IPv6 and either family
// of rules already checked.
func buildClassifiers(context *layout.MemoryContext, body *AssignConfig, rules []AssignRule) error {
	if err := buildFamily(context, &body.V4.Ptr, assignV4, rules, membersOf(rules, AssignIPv4)); err != nil {
		return err
	}
	if err := buildFamily(context, &body.V6.Ptr, assignV6, rules, membersOf(rules, AssignIPv6)); err != nil {
		return err
	}
	return buildAny(context, &body.Any.Ptr, rules, membersOf(rules, AssignAny))
}

// membersOf marks the rules of the family.
func membersOf(rules []AssignRule, family AssignFamily) []bool {
	members := make([]bool, len(rules))
	for idx, rule := range rules {
		members[idx] = rule.Family == family
	}
	return members
}

// buildFamily builds a family's classifier into the box, as the SDK's
// fixture composes it: the source and the destination networks, the
// protocol and the port compiled, the two pairs joined, and the joints
// joined into the first member rule of every pair of their classes.
//
// The compile of the networks reads one side of each rule, the source or
// the destination, picked by its side argument.
func buildFamily[N, R, J any](
	context *layout.MemoryContext,
	box *shm.Ptr[R],
	shape family[N, R, J],
	rules []AssignRule,
	members []bool,
) error {
	node, err := newNode(context, box)
	if err != nil {
		return err
	}
	parts := shape.Rules(node)
	nets, err := newJoin(context, parts.Nets, shape.Nets)
	if err != nil {
		return err
	}
	ports, err := newJoin(context, parts.Transport, transportJoint)
	if err != nil {
		return err
	}
	src := func(rule AssignRule) []netip.Prefix { return rule.Src }
	srcStage, err := shape.Compile(nets.Left.Get(), rules, members, src, context, shape.Prefix+" src")
	if err != nil {
		return err
	}
	dst := func(rule AssignRule) []netip.Prefix { return rule.Dst }
	dstStage, err := shape.Compile(nets.Right.Get(), rules, members, dst, context, shape.Prefix+" dst")
	if err != nil {
		return err
	}
	transportStage, err := buildTransport(context, ports, shape.Prefix, rules, members)
	if err != nil {
		return err
	}
	netsStage, err := srcStage.Join(dstStage, nets.Table, context, shape.Prefix+" nets")
	if err != nil {
		return err
	}
	return netsStage.JoinRules(transportStage, members, parts.Table, context, shape.Prefix+" rules")
}

// buildAny builds the classifier of the rules of either family into the
// box: the protocol and the port joined and decoded into the first
// member rule of every class.
func buildAny(context *layout.MemoryContext, box *shm.Ptr[DecodeJoinLineAttrPortAttr], rules []AssignRule, members []bool) error {
	node, err := newNode(context, box)
	if err != nil {
		return err
	}
	input, err := newJoin(context, &node.Input.Ptr, transportJoint)
	if err != nil {
		return err
	}
	stage, err := buildTransport(context, input, "assign any", rules, members)
	if err != nil {
		return err
	}
	return stage.Decode(members, &node.Map, context, "assign any rules")
}

// buildTransport compiles the protocols and the ports of the member
// rules into the joint's inputs and joins them.
func buildTransport(
	context *layout.MemoryContext,
	node joint[layout.ClassifyAttrLine, layout.ClassifyAttrPort],
	prefix string,
	rules []AssignRule,
	members []bool,
) (*classify.Stage, error) {
	lines := make([]classify.LineRule, len(rules))
	ports := make([]classify.PortRule, len(rules))
	for idx, rule := range rules {
		lines[idx] = classify.LineRule{Ranges: rule.Protos, Absent: !members[idx]}
		ports[idx] = classify.PortRule{Ranges: rule.Ports, Absent: !members[idx]}
	}
	line, err := classify.CompileLine(lines, protoDomain)
	if err != nil {
		return nil, err
	}
	if err := line.Commit(node.Left.Get(), context, prefix+" proto"); err != nil {
		return nil, err
	}
	port := classify.CompilePort(ports)
	if err := port.Commit(node.Right.Get(), context, prefix+" port"); err != nil {
		return nil, err
	}
	return line.Stage().Join(port.Stage(), node.Table, context, prefix+" transport")
}

// compileNet4 compiles one side's IPv4 networks of the member rules into
// the attribute; the compile refuses a network of another family.
func compileNet4(
	attr *layout.ClassifyAttrNet4,
	rules []AssignRule,
	members []bool,
	side func(AssignRule) []netip.Prefix,
	context *layout.MemoryContext,
	name string,
) (*classify.Stage, error) {
	nets := make([]classify.Net4Rule, len(rules))
	for idx, rule := range rules {
		nets[idx] = classify.Net4Rule{Prefixes: side(rule), Absent: !members[idx]}
	}
	compiled, err := classify.CompileNet4(nets)
	if err != nil {
		return nil, err
	}
	return compiled.Stage(), compiled.Commit(attr, context, name)
}

// compileNet6 compiles one side's IPv6 networks of the member rules into
// the attribute, refusing a network of another family.
func compileNet6(
	attr *layout.ClassifyAttrNet6,
	rules []AssignRule,
	members []bool,
	side func(AssignRule) []netip.Prefix,
	context *layout.MemoryContext,
	name string,
) (*classify.Stage, error) {
	nets := make([]classify.Net6Rule, len(rules))
	for idx, rule := range rules {
		nets[idx].Absent = !members[idx]
		if nets[idx].Absent {
			continue
		}
		for _, prefix := range side(rule) {
			if !prefix.IsValid() || !prefix.Addr().Is6() {
				return nil, fmt.Errorf("rule %d: %s is not an IPv6 prefix: %w", idx, prefix, classify.ErrInvalidRule)
			}
			nets[idx].Networks = append(nets[idx].Networks, classify.Net6Network{
				Addr: prefix.Addr().As16(),
				Mask: [16]byte(net.CIDRMask(prefix.Bits(), 128)),
			})
		}
	}
	compiled, err := classify.CompileNet6(nets, attr, context, name)
	if err != nil {
		return nil, err
	}
	return compiled.Stage(), nil
}

// newJoin allocates a zeroed joint into the box and zeroed nodes of both
// its inputs, and returns the joint's parts.
func newJoin[J, L, R any](context *layout.MemoryContext, box *shm.Ptr[J], parts func(*J) joint[L, R]) (joint[L, R], error) {
	allocated, err := newNode(context, box)
	if err != nil {
		return joint[L, R]{}, err
	}
	node := parts(allocated)
	if _, err := newNode(context, node.Left); err != nil {
		return joint[L, R]{}, err
	}
	if _, err := newNode(context, node.Right); err != nil {
		return joint[L, R]{}, err
	}
	return node, nil
}

// newNode allocates a zeroed node from the context into the box, so that
// a later failure frees it with the box.
func newNode[T any](context *layout.MemoryContext, box *shm.Ptr[T]) (*T, error) {
	node := shmalloc.AllocNode[T](context, 0)
	if node == nil {
		return nil, shmalloc.ErrNoMemory
	}
	*node = *new(T)
	box.Set(node)
	return node, nil
}

// destroyAssign frees what the body holds in the SDK's release order,
// field by field, then the header and the block.
func destroyAssign(config *moduleBlock[AssignConfig]) {
	context := &config.Header.Entity.MemoryContext
	body := &config.Body
	freeFamily(context, &body.V4.Ptr, assignV4)
	freeFamily(context, &body.V6.Ptr, assignV6)
	freeBox(context, &body.Any.Ptr, func(node *DecodeJoinLineAttrPortAttr) {
		classify.FreeDecode(&node.Map)
		freeTransport(context, &node.Input.Ptr)
	})
	freeSlice(context, &body.Actions.Ptr, body.Actions.Len)
	finiModule(config)
}

// freeFamily frees a family's classifier the box holds.
func freeFamily[N, R, J any](context *layout.MemoryContext, box *shm.Ptr[R], shape family[N, R, J]) {
	freeBox(context, box, func(node *R) {
		parts := shape.Rules(node)
		classify.FreeRuleTable(parts.Table)
		freeTransport(context, parts.Transport)
		freeBox(context, parts.Nets, func(nets *J) {
			freeJoin(context, shape.Nets(nets), shape.Free, shape.Free)
		})
	})
}

// freeTransport frees the joint of the protocol and the port the box
// holds.
func freeTransport(context *layout.MemoryContext, box *shm.Ptr[transport]) {
	freeBox(context, box, func(node *transport) {
		freeJoin(context, transportJoint(node), classify.FreeLine, classify.FreePort)
	})
}

// freeJoin frees a joint's table, then its right input and its left one.
func freeJoin[L, R any](context *layout.MemoryContext, node joint[L, R], freeLeft func(*L), freeRight func(*R)) {
	classify.FreeJoin(node.Table)
	freeBox(context, node.Right, freeRight)
	freeBox(context, node.Left, freeLeft)
}

// freeBox frees what the node a box holds owns, then the node's block,
// and empties the box; an empty box is skipped.
func freeBox[T any](context *layout.MemoryContext, box *shm.Ptr[T], free func(*T)) {
	node := box.Get()
	if node == nil {
		return
	}
	free(node)
	shmalloc.FreeNode(context, node, 0)
	box.Set(nil)
}
