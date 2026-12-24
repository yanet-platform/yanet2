package acloperator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/logging"
	"github.com/yanet-platform/yanet2/common/go/operator"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	l3b "github.com/yanet-platform/yanet2/operators/l3b"
)

type Config struct {
	ConfigMaxExportBytes uint32                 `yaml:"config_max_export_bytes"`
	Logging              logging.Config         `yaml:"logging"`
	Gateway              operator.GatewayConfig `yaml:"gateway"`
	Services             string                 `yaml:"services"`
	Rules                string                 `yaml:"rules"`
	Interval             time.Duration          `yaml:"interval"`
	Timeout              time.Duration          `yaml:"timeout"`
}

func (m *Config) LoggingConfig() *logging.Config { return &m.Logging }

type process struct {
	config *Config
	conn   *grpc.ClientConn
	log    *zap.Logger
}

type options struct {
	Log *zap.Logger
}

type Option func(*options)

func WithLog(log *zap.Logger) Option {
	return func(opts *options) { opts.Log = log }
}

func NewOperator(config *Config, opts ...Option) (operator.Runnable, error) {
	if config.Services == "" || config.Rules == "" || config.Interval <= 0 || config.Timeout <= 0 {
		return nil, errors.New("services, rules, interval and timeout required")
	}
	if config.Gateway.TLS == nil || len(config.Gateway.TLS.KeyPairs) == 0 {
		return nil, errors.New("gateway client TLS credentials required")
	}
	conn, err := operator.DialGatewayWith(config.Gateway, []grpc.DialOption{grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(256 << 20))})
	if err != nil {
		return nil, err
	}
	settings := options{Log: zap.NewNop()}
	for _, opt := range opts {
		opt(&settings)
	}
	return &process{config: config, conn: conn, log: settings.Log}, nil
}

func (m *process) Close() error { return m.conn.Close() }

func (m *process) Run(ctx context.Context) error {
	writer, err := os.OpenFile(m.config.Services+".acl.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer writer.Close()
	if err = unix.Flock(int(writer.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	client := pb.NewL3BServiceClient(m.conn)
	ctx = l3b.WithExportBudget(ctx, m.config.ConfigMaxExportBytes)
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, m.config.Timeout)
		err := Reconcile(attempt, client, m.config.Services, m.config.Rules)
		cancel()
		if err != nil {
			m.log.Warn("service policy reconciliation", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(m.config.Interval):
		}
	}
	return nil
}

type reference struct{ source, key string }

func readRules(path string) (map[reference]*pb.PolicyBinding, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: expected a regular file", path)
	}
	const limit = 16 << 20
	body, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	var input pb.PolicySnapshot
	if len(body) > limit || protojson.Unmarshal(body, &input) != nil || !input.Complete {
		return nil, errors.New("invalid or incomplete ACL snapshot")
	}
	// ProtoJSON treats null as absence, which could turn a broken feed into a withdrawal.
	decoder := json.NewDecoder(bytes.NewReader(body))
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil || token == nil {
			return nil, errors.New("invalid or null ACL input")
		}
	}
	rules := map[reference]*pb.PolicyBinding{}
	for _, p := range input.Policies {
		if err := p.Validate(); err != nil {
			return nil, err
		}
		p.Normalize()
		if _, err := acl.ConvertRules(p.Rules); err != nil {
			return nil, err
		}
		ref := reference{p.PolicyRef.Source, p.PolicyRef.Key}
		if rules[ref] != nil || p.Protective() {
			return nil, errors.New("duplicate policy or reserved revision")
		}
		rules[ref] = p
	}
	return rules, nil
}

// Each remaining Service gets a share of the unused time.
func operationContext(ctx context.Context, remaining int) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithTimeout(ctx, time.Until(deadline)/time.Duration(remaining))
	}
	return context.WithCancel(ctx)
}

func transientRead(err error) bool {
	return deadlineExceeded(err) || errors.Is(err, context.Canceled) ||
		status.Code(err) == codes.Canceled || status.Code(err) == codes.Unavailable
}

func deadlineExceeded(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded
}

func matchesResult(name string, r l3b.PolicyResult, page *pb.PublicationStatusPage) bool {
	return page.GetObject().GetName() == name && bytes.Equal(page.Object.Incarnation, r.Incarnation) &&
		bytes.Equal(page.AcceptedToken, r.ServiceToken) && bytes.Equal(page.PolicyToken, r.PolicyToken) && len(page.PolicyPublication) != 0
}

func confirmedPrior(ctx context.Context, c pb.L3BServiceClient, prior l3b.PolicyResult, state *pb.ServiceState, v *pb.AcceptedVersion) bool {
	if !prior.Ready || prior.Protective || state.Policy == nil || state.Policy.Protective() ||
		prior.Source != state.PolicyRef.Source || prior.Key != state.PolicyRef.Key || prior.Revision != state.Policy.Revision ||
		!bytes.Equal(prior.Incarnation, v.Incarnation) || !bytes.Equal(prior.ServiceToken, v.Token) ||
		!bytes.Equal(prior.PolicyToken, state.PolicyToken) || len(prior.Publication) == 0 {
		return false
	}
	reply, err := c.GetServiceStatus(ctx, &pb.GetServiceStatusRequest{Name: state.Name})
	page := reply.GetPage()
	return err == nil && matchesResult(state.Name, prior, page) && bytes.Equal(page.PolicyPublication, prior.Publication) &&
		page.Adoption == pb.Adoption_ADOPTION_ADOPTED
}

func Reconcile(ctx context.Context, c pb.L3BServiceClient, path, source string) error {
	lock, snapshot, results, err := l3b.PolicyIntent(path)
	if err != nil {
		return err
	}
	defer lock.Close()
	rules, err := readRules(source)
	if err != nil {
		return err
	}
	desired := map[string]*pb.PolicyBinding{}
	previous := map[string]l3b.PolicyResult{}
	for name, ref := range snapshot.Policies {
		policy := rules[reference{ref.Source, ref.Key}]
		protective := policy == nil
		if protective {
			policy = &pb.PolicyBinding{PolicyRef: ref, Revision: fmt.Sprintf("missing:%d", snapshot.Version), DenyAll: new(true)}
		}
		desired[name] = policy
		prior := results.Services[name]
		if prior.Source != ref.Source || prior.Key != ref.Key || prior.Revision != policy.Revision || prior.Protective != protective {
			results.Services[name] = l3b.PolicyResult{Source: ref.Source, Key: ref.Key, Revision: policy.Revision, Protective: protective}
			previous[name] = prior
		}
	}
	// Revoke stale evidence before the first write, including a lost reply.
	if len(previous) != 0 {
		if err := results.Save(ctx, path, true); err != nil && !errors.Is(err, l3b.ErrPolicyResultsFull) {
			return err
		}
	}
	names := slices.Sorted(maps.Keys(desired))
	apply := func(attempt context.Context, name string) error {
		p := desired[name]
		result := results.Services[name]
		state, v, err := l3b.ReadParent(attempt, c, name)
		if err != nil {
			if !transientRead(err) {
				result.Publication = nil
				results.Services[name] = result
			}
			return err
		}
		// Invalidate the entire proof before applying or observing a different
		// identity. A failed read must never splice old and new confirmations.
		if !bytes.Equal(result.Incarnation, v.Incarnation) || !bytes.Equal(result.ServiceToken, v.Token) ||
			!bytes.Equal(result.PolicyToken, state.PolicyToken) || !proto.Equal(state.PolicyRef, p.PolicyRef) || state.Policy.GetRevision() != p.Revision {
			result.Publication = nil
			results.Services[name] = result
		}
		if !proto.Equal(state.PolicyRef, p.PolicyRef) {
			return fmt.Errorf("%s: waiting for policy reference", name)
		}
		if !proto.Equal(state.Policy, p) {
			if state.Policy.GetRevision() == p.Revision {
				return fmt.Errorf("%s: immutable policy revision conflict: %s", name, p.Revision)
			}
			_, applyErr := c.ApplyServicePolicy(attempt, &pb.ApplyServicePolicyRequest{Service: &pb.ObjectRef{Name: name, Incarnation: v.Incarnation}, ExpectedToken: v.Token, ExpectedPolicyToken: state.PolicyToken, Policy: p})
			actual, version, readErr := l3b.ReadParent(attempt, c, name)
			if readErr == nil && status.Code(applyErr) == codes.InvalidArgument && !p.Protective() &&
				proto.Equal(v, version) && proto.Equal(state, actual) && confirmedPrior(attempt, c, previous[name], actual, version) {
				results.Services[name] = previous[name]
				return applyErr
			}
			if readErr != nil || !proto.Equal(v, version) || !proto.Equal(actual.Policy, p) {
				unconfirmed := fmt.Errorf("%s: policy unconfirmed", name)
				if deadlineExceeded(readErr) {
					return errors.Join(readErr, applyErr, unconfirmed)
				}
				return errors.Join(applyErr, readErr, unconfirmed)
			}
			state = actual
		}
		result.Incarnation = v.Incarnation
		result.ServiceToken = v.Token
		result.PolicyToken = state.PolicyToken
		results.Services[name] = result
		return nil
	}
	observe := func(attempt context.Context, name string) error {
		r := results.Services[name]
		reply, err := c.GetServiceStatus(attempt, &pb.GetServiceStatusRequest{Name: name})
		if transientRead(err) {
			return err
		}
		page := reply.GetPage()
		if err != nil || !matchesResult(name, r, page) {
			r.Publication = nil
			results.Services[name] = r
			return errors.Join(err, fmt.Errorf("%s: unconfirmed revision %s", name, r.Revision))
		}
		r.Ready = !r.Protective
		r.Publication = page.PolicyPublication
		results.Services[name] = r
		return nil
	}

	// Alternate shared passes with a full-budget retry for the first
	// timed-out Service. Resume after it so a stuck writer cannot monopolize retries.
	if len(names) == 0 {
		return results.Save(ctx, path, false)
	}
	first := int(results.First % uint64(len(names)))
	retry := results.Retry
	results.Retry = false
	if retry {
		results.First = uint64((first + 1) % len(names))
	}
	var failures error
	for idx := range names {
		if ctx.Err() != nil {
			failures = errors.Join(failures, ctx.Err())
			break
		}
		pos := (first + idx) % len(names)
		name := names[pos]
		remaining := len(names) - idx
		if retry && idx == 0 {
			remaining = 1
		}
		attempt, cancel := operationContext(ctx, remaining)
		err := apply(attempt, name)
		if err == nil {
			err = observe(attempt, name)
		}
		if err != nil && !retry && !results.Retry && (deadlineExceeded(err) || deadlineExceeded(attempt.Err())) {
			results.First, results.Retry = uint64(pos), true
		}
		cancel()
		failures = errors.Join(failures, err)
	}
	return errors.Join(failures, results.Save(ctx, path, false))
}
