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
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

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
	Left  *shm.Box[L]
	Right *shm.Box[R]
}

// rulesNode is a family's rules node as its parts: its rule table and the
// boxes of the joint of the networks and of the transport.
type rulesNode[J any] struct {
	Table     *layout.RuleTable
	Nets      *shm.Box[J]
	Transport *shm.Box[transport]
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
		entity *layout.CpEntity,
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
			return rulesNode[JoinNet4AttrNet4Attr]{Table: &node.Table, Nets: &node.Left, Transport: &node.Right}
		},
		Nets: func(node *JoinNet4AttrNet4Attr) joint[layout.ClassifyAttrNet4, layout.ClassifyAttrNet4] {
			return joint[layout.ClassifyAttrNet4, layout.ClassifyAttrNet4]{Table: &node.Table, Left: &node.Left, Right: &node.Right}
		},
		Compile: compileNet4,
		Free:    classify.FreeNet4,
	}
	assignV6 = family[layout.ClassifyAttrNet6, RulesJoinNet6AttrNet6AttrJoinLineAttrPortAttr, JoinNet6AttrNet6Attr]{
		Prefix: "assign v6",
		Rules: func(node *RulesJoinNet6AttrNet6AttrJoinLineAttrPortAttr) rulesNode[JoinNet6AttrNet6Attr] {
			return rulesNode[JoinNet6AttrNet6Attr]{Table: &node.Table, Nets: &node.Left, Transport: &node.Right}
		},
		Nets: func(node *JoinNet6AttrNet6Attr) joint[layout.ClassifyAttrNet6, layout.ClassifyAttrNet6] {
			return joint[layout.ClassifyAttrNet6, layout.ClassifyAttrNet6]{Table: &node.Table, Left: &node.Left, Right: &node.Right}
		},
		Compile: compileNet6,
		Free:    classify.FreeNet6,
	}
)

// transportJoint returns the parts of the joint of the protocol and the
// port.
func transportJoint(node *transport) joint[layout.ClassifyAttrLine, layout.ClassifyAttrPort] {
	return joint[layout.ClassifyAttrLine, layout.ClassifyAttrPort]{Table: &node.Table, Left: &node.Left, Right: &node.Right}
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
func NewAssignConfig(owner *agent.Agent, name string, rules []AssignRule) (*AssignHandle, error) {
	for idx, rule := range rules {
		if err := checkAssignRule(rule); err != nil {
			return nil, fmt.Errorf("rule %d of assign module %q: %w", idx, name, err)
		}
	}
	return sdk.BuildModule(owner, name, func(config *AssignModule) error {
		return buildAssign(config, rules)
	})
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
func buildAssign(config *AssignModule, rules []AssignRule) error {
	entity := &config.Header.Entity
	context := &entity.MemoryContext
	body := &config.Body
	if err := buildClassifiers(entity, body, rules); err != nil {
		return err
	}
	actions, err := newSlice(context, &body.Actions, uint64(len(rules)))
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
// the memory of the entity's context, as NewAssignConfig does: those of
// IPv4, IPv6 and either family, the actions left to the caller.
//
// Rules are refused as NewAssignConfig refuses them, before anything is
// allocated. Nodes are allocated parent first, so a failure leaves what the
// build took reachable from the body.
func BuildAssignClassifiers(entity *layout.CpEntity, body *AssignConfig, rules []AssignRule) error {
	for idx, rule := range rules {
		if err := checkAssignRule(rule); err != nil {
			return fmt.Errorf("rule %d: %w", idx, err)
		}
	}
	return buildClassifiers(entity, body, rules)
}

// buildClassifiers builds the classifiers of IPv4, IPv6 and either family
// of rules already checked in the entity's context, their prefix trees,
// value tables and rule tables virtual slices of the entity.
func buildClassifiers(entity *layout.CpEntity, body *AssignConfig, rules []AssignRule) error {
	if err := buildFamily(entity, &body.V4, assignV4, rules, membersOf(rules, AssignIPv4)); err != nil {
		return err
	}
	if err := buildFamily(entity, &body.V6, assignV6, rules, membersOf(rules, AssignIPv6)); err != nil {
		return err
	}
	return buildAny(entity, &body.Any, rules, membersOf(rules, AssignAny))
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
	entity *layout.CpEntity,
	box *shm.Box[R],
	shape family[N, R, J],
	rules []AssignRule,
	members []bool,
) error {
	context := &entity.MemoryContext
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
	srcStage, err := shape.Compile(nets.Left.Ptr.Get(), rules, members, src, entity, shape.Prefix+" src")
	if err != nil {
		return err
	}
	dst := func(rule AssignRule) []netip.Prefix { return rule.Dst }
	dstStage, err := shape.Compile(nets.Right.Ptr.Get(), rules, members, dst, entity, shape.Prefix+" dst")
	if err != nil {
		return err
	}
	transportStage, err := buildTransport(entity, ports, shape.Prefix, rules, members)
	if err != nil {
		return err
	}
	netsStage, err := srcStage.Join(dstStage, nets.Table, entity, shape.Prefix+" nets")
	if err != nil {
		return err
	}
	return netsStage.JoinRules(transportStage, members, parts.Table, entity, shape.Prefix+" rules")
}

// buildAny builds the classifier of the rules of either family into the
// box: the protocol and the port joined and decoded into the first
// member rule of every class, all in the entity's context.
func buildAny(entity *layout.CpEntity, box *shm.Box[DecodeJoinLineAttrPortAttr], rules []AssignRule, members []bool) error {
	context := &entity.MemoryContext
	node, err := newNode(context, box)
	if err != nil {
		return err
	}
	input, err := newJoin(context, &node.Input, transportJoint)
	if err != nil {
		return err
	}
	stage, err := buildTransport(entity, input, "assign any", rules, members)
	if err != nil {
		return err
	}
	return stage.Decode(members, &node.Map, context, "assign any rules")
}

// buildTransport compiles the protocols and the ports of the member
// rules into the joint's inputs in the entity's context and joins them
// into a table of the entity.
func buildTransport(
	entity *layout.CpEntity,
	node joint[layout.ClassifyAttrLine, layout.ClassifyAttrPort],
	prefix string,
	rules []AssignRule,
	members []bool,
) (*classify.Stage, error) {
	lines := make([]classify.LineRule, len(rules))
	ports := make([]classify.PortRule, len(rules))
	for idx, rule := range rules {
		// The conditions a member rule leaves absent are the whole
		// domains spelled explicitly: an empty range set matches
		// nothing.
		protos, portsOfRule := rule.Protos, rule.Ports
		if members[idx] {
			if len(protos) == 0 {
				protos = []classify.LineRange{{From: 0, To: protoDomain - 1}}
			}
			if len(portsOfRule) == 0 {
				portsOfRule = []classify.PortRange{{From: 0, To: 65535}}
			}
		}
		lines[idx] = classify.LineRule{Ranges: protos, Absent: !members[idx]}
		ports[idx] = classify.PortRule{Ranges: portsOfRule, Absent: !members[idx]}
	}
	line, err := classify.CompileLine(lines, protoDomain)
	if err != nil {
		return nil, err
	}
	context := &entity.MemoryContext
	if err := line.Commit(node.Left.Ptr.Get(), context, prefix+" proto"); err != nil {
		return nil, err
	}
	port := classify.CompilePort(ports)
	if err := port.Commit(node.Right.Ptr.Get(), context, prefix+" port"); err != nil {
		return nil, err
	}
	return line.Stage().Join(port.Stage(), node.Table, entity, prefix+" transport")
}

// compileNet4 compiles one side's IPv4 networks of the member rules into
// the attribute. The compile refuses a network of another family.
func compileNet4(
	attr *layout.ClassifyAttrNet4,
	rules []AssignRule,
	members []bool,
	side func(AssignRule) []netip.Prefix,
	entity *layout.CpEntity,
	name string,
) (*classify.Stage, error) {
	nets := make([]classify.Net4Rule, len(rules))
	for idx, rule := range rules {
		prefixes := side(rule)
		if members[idx] && len(prefixes) == 0 {
			// A member rule leaving the side absent matches every
			// address of it: the wildcard is spelled explicitly,
			// since an empty network set matches nothing.
			prefixes = []netip.Prefix{netip.PrefixFrom(netip.AddrFrom4([4]byte{}), 0)}
		}
		nets[idx] = classify.Net4Rule{Prefixes: prefixes, Absent: !members[idx]}
	}
	compiled, err := classify.CompileNet4(nets)
	if err != nil {
		return nil, err
	}
	return compiled.Stage(), compiled.Commit(attr, entity, name)
}

// compileNet6 compiles one side's IPv6 networks of the member rules into
// the attribute, refusing a network of another family.
func compileNet6(
	attr *layout.ClassifyAttrNet6,
	rules []AssignRule,
	members []bool,
	side func(AssignRule) []netip.Prefix,
	entity *layout.CpEntity,
	name string,
) (*classify.Stage, error) {
	nets := make([]classify.Net6Rule, len(rules))
	for idx, rule := range rules {
		nets[idx].Absent = !members[idx]
		if nets[idx].Absent {
			continue
		}
		prefixes := side(rule)
		if len(prefixes) == 0 {
			// A member rule leaving the side absent matches every
			// address of it: the wildcard is spelled explicitly,
			// since an empty network set matches nothing.
			prefixes = []netip.Prefix{netip.MustParsePrefix("::/0")}
		}
		for _, prefix := range prefixes {
			if !prefix.IsValid() || !prefix.Addr().Is6() {
				return nil, fmt.Errorf("rule %d: %s is not an IPv6 prefix: %w", idx, prefix, classify.ErrInvalidRule)
			}
			nets[idx].Networks = append(nets[idx].Networks, classify.Net6Network{
				Addr: prefix.Addr().As16(),
				Mask: [16]byte(net.CIDRMask(prefix.Bits(), 128)),
			})
		}
	}
	compiled, err := classify.CompileNet6(nets, attr, entity, name)
	if err != nil {
		return nil, err
	}
	return compiled.Stage(), nil
}

// newJoin allocates a zeroed joint into the box and zeroed nodes of both
// its inputs, and returns the joint's parts.
func newJoin[J, L, R any](context *layout.MemoryContext, box *shm.Box[J], parts func(*J) joint[L, R]) (joint[L, R], error) {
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
func newNode[T any](context *layout.MemoryContext, box *shm.Box[T]) (*T, error) {
	node := shmalloc.AllocNode[T](context, 0)
	if node == nil {
		return nil, shmalloc.ErrNoMemory
	}
	*node = *new(T)
	box.Ptr.Set(node)
	return node, nil
}

// ReleaseResources frees the classifiers and their actions.
func (m *AssignModule) ReleaseResources() {
	context := &m.Header.Entity.MemoryContext
	body := &m.Body
	freeFamily(context, &body.V4, assignV4)
	freeFamily(context, &body.V6, assignV6)
	freeBox(context, &body.Any, func(node *DecodeJoinLineAttrPortAttr) {
		classify.FreeDecode(&node.Map)
		freeTransport(context, &node.Input)
	})
	sdk.FreeSlice(context, &body.Actions)
}

// freeFamily frees a family's classifier the box holds in the context.
func freeFamily[N, R, J any](context *layout.MemoryContext, box *shm.Box[R], shape family[N, R, J]) {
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
// holds in the context.
func freeTransport(context *layout.MemoryContext, box *shm.Box[transport]) {
	freeBox(context, box, func(node *transport) {
		freeJoin(context, transportJoint(node), classify.FreeLine, classify.FreePort)
	})
}

// freeJoin frees a joint's table, then its right input and its left one,
// from the context.
func freeJoin[L, R any](context *layout.MemoryContext, node joint[L, R], freeLeft func(*L), freeRight func(*R)) {
	classify.BindJoint(node.Table).Release(context)
	freeBox(context, node.Right, freeRight)
	freeBox(context, node.Left, freeLeft)
}

// freeBox frees what the node a box holds owns, then the node's block,
// and empties the box; an empty box is skipped.
func freeBox[T any](context *layout.MemoryContext, box *shm.Box[T], free func(*T)) {
	node := box.Ptr.Get()
	if node == nil {
		return
	}
	free(node)
	shmalloc.FreeNode(context, node, 0)
	box.Ptr.Set(nil)
}
