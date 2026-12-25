package l3boperator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

var errPolicyPending = errors.New("waiting for policy confirmation")

type PolicyResult struct {
	Source, Key, Revision                               string
	Protective, Ready                                   bool
	Incarnation, ServiceToken, PolicyToken, Publication []byte
}

type PolicyResults struct {
	Version  uint64
	Digest   [32]byte
	Services map[string]PolicyResult
	First    uint64 `json:",omitempty"`
	Retry    bool   `json:",omitempty"`
}

// Hold the same snapshot lock as the parent writer until the result is durable.
func PolicyIntent(path string) (*os.File, *ServicesSnapshot, *PolicyResults, error) {
	lock, err := LockIntent(path)
	if err != nil {
		return nil, nil, nil, err
	}
	snapshot, stamp, err := publishedSnapshot(path)
	if err != nil || snapshot.Policies == nil || !stamp.Confirmed(lock) {
		lock.Close()
		return nil, nil, nil, errIncomplete
	}
	results := &PolicyResults{Version: stamp.Version(), Digest: stamp.Digest(), Services: map[string]PolicyResult{}}
	if prior, err := readResults(path, stamp); err == nil {
		results = prior
	}
	return lock, snapshot, results, nil
}

func readResults(path string, stamp intent) (*PolicyResults, error) {
	data, err := readBounded(path+".acl", snapshotLimit)
	if err != nil {
		return nil, err
	}
	var results PolicyResults
	if json.Unmarshal(data, &results) != nil || results.Services == nil {
		return nil, errIncomplete
	}
	if results.Version < stamp.Version() {
		return nil, errPolicyPending
	}
	if results.Version != stamp.Version() || results.Digest != stamp.Digest() {
		return nil, errIncomplete
	}
	return &results, nil
}

var ErrPolicyResultsFull = errors.New("ACL evidence exceeds snapshot budget; confirmation revoked")

func (m *PolicyResults) Save(ctx context.Context, path string, revoke bool) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	overflow := len(data) > snapshotLimit
	if overflow {
		// Invalidate every prior lease even when the new evidence cannot fit.
		data, err = json.Marshal(PolicyResults{Version: m.Version, Digest: m.Digest, First: m.First, Retry: m.Retry, Services: map[string]PolicyResult{}})
		if err != nil {
			return err
		}
	}
	// An unchanged reconciliation must not fence unrelated VIP renewals.
	if !revoke && !overflow {
		if previous, err := readBounded(path+".acl", snapshotLimit); err == nil && bytes.Equal(previous, data) {
			return nil
		}
	}
	err = installFile(path+".acl", data, func(temp, dest string) error {
		lock, err := os.OpenFile(path+".lock", os.O_RDWR, 0)
		if err != nil {
			return err
		}
		defer lock.Close()
		if !revoke && !overflow {
			if err := lockEvidence(lock, unix.F_WRLCK); err == nil {
				return os.Rename(temp, dest)
			} else if !errors.Is(err, unix.EAGAIN) {
				return err
			}
		}
		if err := unix.FcntlFlock(lock.Fd(), unix.F_OFD_SETLK, &unix.Flock_t{Type: unix.F_WRLCK, Start: 2, Len: 1}); err != nil {
			return err
		}
		wait := ctx
		if _, ok := ctx.Deadline(); !ok {
			var cancel context.CancelFunc
			wait, cancel = context.WithTimeout(ctx, time.Second)
			defer cancel()
		}
		for {
			if wait.Err() != nil {
				return wait.Err()
			}
			err := lockEvidence(lock, unix.F_WRLCK)
			if err == nil {
				return os.Rename(temp, dest)
			}
			if !errors.Is(err, unix.EAGAIN) {
				return err
			}
			select {
			case <-wait.Done():
				return wait.Err()
			case <-time.After(time.Millisecond):
			}
		}
	})
	if err == nil && overflow {
		return ErrPolicyResultsFull
	}
	return err
}

// Byte zero signals an intent writer. Byte one fences CAS and handoff.
// A writer reserves byte two before waiting for existing readers to drain.
func lockEvidence(lock *os.File, kind int16) error {
	return unix.FcntlFlock(lock.Fd(), unix.F_OFD_SETLK, &unix.Flock_t{Type: kind, Start: 1, Len: 1})
}

func checkPolicies(ctx context.Context, c pb.L3BServiceClient, lock *os.File, path string, snapshot *ServicesSnapshot, stamp intent, target ServingTarget, workers map[string]bool, cohort []byte) error {
	results, err := readResults(path, stamp)
	if err != nil {
		return err
	}
	pending := false
	seen := map[string][]byte{}
	for _, vs := range target.Services {
		name := vs.Parent.Name
		if id, ok := seen[name]; ok {
			if !bytes.Equal(id, vs.Parent.Incarnation) {
				return errIncomplete
			}
			continue
		}
		seen[name] = vs.Parent.Incarnation
		result, ok := results.Services[name]
		ref := snapshot.Policies[name]
		if !ok || ref == nil || result.Protective || result.Source != ref.Source || result.Key != ref.Key || result.Revision == "" {
			return errIncomplete
		}
		if len(result.PolicyToken) == 0 {
			pending = true
			continue
		}
		if !result.Ready || !bytes.Equal(result.Incarnation, vs.Parent.Incarnation) || len(result.Publication) == 0 {
			return errIncomplete
		}
		state, version, err := ReadParent(ctx, c, name)
		if err != nil {
			return err
		}
		if !proto.Equal(state.PolicyRef, ref) || state.Policy.Protective() || state.Policy.GetRevision() != result.Revision || !bytes.Equal(version.Incarnation, result.Incarnation) || !bytes.Equal(version.Token, result.ServiceToken) || !bytes.Equal(state.PolicyToken, result.PolicyToken) {
			return errIncomplete
		}
		observed := map[string]bool{}
		err = scanStatusPages(defaultPageBudget, func() bool { return len(observed) == len(workers) }, func(cursor []byte) (*pb.PageEnd, error) {
			r, err := c.GetServiceStatus(ctx, &pb.GetServiceStatusRequest{Name: name, Cursor: cursor})
			if err != nil {
				return nil, err
			}
			p := r.GetPage()
			if p == nil || !proto.Equal(p.Object, vs.Parent) || !bytes.Equal(p.AcceptedToken, version.Token) || !bytes.Equal(p.PolicyToken, result.PolicyToken) || !bytes.Equal(p.PolicyPublication, result.Publication) || !bytes.Equal(p.Cohort, cohort) {
				return nil, errIncomplete
			}
			if len(p.TargetPublication) != 0 && !bytes.Equal(p.TargetPublication, target.Publication) &&
				(p.Adoption == pb.Adoption_ADOPTION_PENDING || p.Adoption == pb.Adoption_ADOPTION_ADOPTED) {
				return nil, errPublicationChanged
			}
			if p.Adoption != pb.Adoption_ADOPTION_ADOPTED || len(p.TargetPublication) == 0 {
				return nil, errIncomplete
			}
			for _, worker := range p.Workers {
				id := string(worker.GetWorkerId())
				if !workers[id] || observed[id] || worker.Adoption != pb.Adoption_ADOPTION_ADOPTED || !bytes.Equal(worker.Publication, target.Publication) {
					return nil, errIncomplete
				}
				observed[id] = true
			}
			return p.End, nil
		})
		if err != nil {
			return err
		}
		if len(observed) == 0 || !maps.Equal(workers, observed) {
			return errIncomplete
		}
	}
	if pending {
		return errPolicyPending
	}
	if err := lockEvidence(lock, unix.F_RDLCK); err != nil {
		if errors.Is(err, unix.EAGAIN) {
			return errPolicyPending
		}
		return err
	}
	probe := unix.Flock_t{Type: unix.F_RDLCK, Start: 2, Len: 1}
	if err := unix.FcntlFlock(lock.Fd(), unix.F_OFD_GETLK, &probe); err != nil {
		return err
	}
	if probe.Type != unix.F_UNLCK {
		if err := lockEvidence(lock, unix.F_UNLCK); err != nil {
			return err
		}
		return errPolicyPending
	}
	latest, err := readResults(path, stamp)
	if err != nil {
		return err
	}
	for name := range seen {
		a, b := results.Services[name], latest.Services[name]
		if a.Source != b.Source || a.Key != b.Key || a.Revision != b.Revision || !b.Ready || b.Protective || !bytes.Equal(a.Incarnation, b.Incarnation) || !bytes.Equal(a.ServiceToken, b.ServiceToken) || !bytes.Equal(a.PolicyToken, b.PolicyToken) || !bytes.Equal(a.Publication, b.Publication) {
			return errIncomplete
		}
	}
	return nil
}
