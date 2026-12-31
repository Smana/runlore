// SPDX-License-Identifier: Apache-2.0

package action

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/logging"
	"github.com/Smana/runlore/internal/providers"
)

// ErrNoPending is returned when an approval id is unknown, already consumed, or expired.
var ErrNoPending = errors.New("no pending action")

// ErrRunning is returned, together with ErrNoPending, for an action that is running now.
var ErrRunning = errors.New("it is running now")

const (
	// actionTimeout bounds one approved action, which no caller can cancel.
	actionTimeout = 2 * time.Minute
	// preflightTimeout bounds one preflight. A revert can take 20 seconds of forge requests,
	// and a preflight cut short withdraws a valid action.
	preflightTimeout = time.Minute
	// maxDescribe is the longest target a card shows whole; a longer one gets no button.
	// Kubernetes names end at 253 bytes, so only an invented target reaches it.
	maxDescribe = 1000
)

// Executor runs an approved action against the cluster.
type Executor interface {
	Execute(ctx context.Context, a providers.Action) error
}

// Pending is an action awaiting human approval.
type Pending struct {
	ID      string
	Action  providers.Action
	Cluster string `json:"cluster,omitempty"`
}

// Approvals queues actions proposed under "approve" mode until a human approves
// (then it executes via the Executor) or rejects them. In-memory, held on the
// leader; entries expire after a TTL.
type Approvals struct {
	exec             Executor
	policy           *Policy
	audit            audit.Auditor
	ttl              time.Duration
	timeout          time.Duration
	preflightTimeout time.Duration
	log              *slog.Logger
	now              func() time.Time

	mu             sync.Mutex
	clusterAllowed func(string) bool
	pending        map[string]*entry
	running        int
	idle           chan struct{} // closed when running drops to zero
}

type entry struct {
	action  providers.Action
	created time.Time
	running bool
}

// NewApprovals builds an approval queue. A nil auditor falls back to a no-op.
func NewApprovals(exec Executor, policy *Policy, aud audit.Auditor, log *slog.Logger) *Approvals {
	if aud == nil {
		aud = audit.Nop{}
	}
	return &Approvals{exec: exec, policy: policy, audit: aud, ttl: 30 * time.Minute,
		timeout: actionTimeout, preflightTimeout: preflightTimeout, log: log, now: time.Now, pending: map[string]*entry{}}
}

// SetClusterAllowed installs a predicate controlling which clusters are eligible
// for cluster-mutating approvals. A nil predicate allows every cluster.
func (a *Approvals) SetClusterAllowed(fn func(string) bool) {
	a.mu.Lock()
	a.clusterAllowed = fn
	a.mu.Unlock()
}

// ClusterAllowed reports whether cluster-mutating actions are allowed on cluster.
// Returns true when no predicate is configured.
func (a *Approvals) ClusterAllowed(cluster string) bool {
	a.mu.Lock()
	fn := a.clusterAllowed
	a.mu.Unlock()
	if fn == nil {
		return true
	}
	return fn(cluster)
}

// Offer registers an action for approval, unless approving it could not work: the reason
// is then the error, and the action is only a suggestion.
func (a *Approvals) Offer(ctx context.Context, act providers.Action) (string, error) {
	if act.Op == "" {
		return "", errors.New("it has no operation to run")
	}
	if u, ok := a.audit.(interface{ Usable() error }); ok {
		if err := u.Usable(); err != nil {
			return "", fmt.Errorf("the action log cannot be used: %w", err)
		}
	}
	if len(Describe(act)) > maxDescribe {
		return "", errors.New("its target is too long to show in full")
	}
	if err := a.preflight(ctx, act); err != nil {
		return "", err
	}
	return a.Register(act), nil
}

func (a *Approvals) preflight(ctx context.Context, act providers.Action) error {
	p, ok := a.exec.(Preflighter)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, a.preflightTimeout)
	defer cancel()
	return p.Preflight(ctx, clone(act))
}

// clone copies what an action points to, so that what runs is what was registered.
func clone(act providers.Action) providers.Action {
	if act.Revert != nil {
		cp := *act.Revert
		cp.Evidence = slices.Clone(cp.Evidence)
		act.Revert = &cp
	}
	if act.Cause != nil {
		c := *act.Cause
		act.Cause = &c
	}
	return act
}

// Register queues an action for approval and returns its id.
func (a *Approvals) Register(act providers.Action) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := newID()
	a.pending[id] = &entry{action: clone(act), created: a.now()}
	return id
}

// newID returns an unguessable approval id. Ids appear in Slack button values and
// on the HTTP approve/reject path; a sequential "a%d" id is trivially enumerable,
// so a crypto/rand id is defense-in-depth behind the auth gates. crypto/rand.Read
// does not return an error on supported platforms (Go 1.24+).
func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// List returns the actions awaiting a decision.
func (a *Approvals) List() []Pending {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.gc()
	out := make([]Pending, 0, len(a.pending))
	for id, e := range a.pending {
		if !e.running {
			out = append(out, Pending{ID: id, Action: clone(e.action), Cluster: e.action.Cluster})
		}
	}
	return out
}

// IsPending reports whether id can still be approved.
func (a *Approvals) IsPending(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.gc()
	e, ok := a.pending[id]
	return ok && !e.running
}

// claim marks id as running, so that two approvals at once run it once.
func (a *Approvals) claim(id string) (providers.Action, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.gc()
	e, ok := a.pending[id]
	if !ok {
		return providers.Action{}, fmt.Errorf("%w %q", ErrNoPending, id)
	}
	if e.running {
		return providers.Action{}, fmt.Errorf("%w %q: %w", ErrNoPending, id, ErrRunning)
	}
	e.running = true
	if a.running == 0 {
		a.idle = make(chan struct{})
	}
	a.running++
	return clone(e.action), nil
}

// release ends a claim. An action that is not done can be approved again until it expires.
func (a *Approvals) release(id string, done bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if e, ok := a.pending[id]; ok {
		if done {
			delete(a.pending, id)
		} else {
			e.running = false
		}
	}
	if a.running--; a.running == 0 {
		close(a.idle)
	}
}

// Approve executes the pending action after re-checking the envelope. The executor makes
// its preflight's checks again itself (Preflighter).
// It runs on a context of its own, so a caller that hangs up cannot stop it halfway, and
// within a time limit. An action that fails stays pending until it expires. actor
// identifies the approver for the audit trail. The action is returned with an execution
// error too, to say what failed.
func (a *Approvals) Approve(ctx context.Context, id, actor string) (providers.Action, error) {
	claimed, err := a.claim(id)
	if err != nil {
		return providers.Action{}, err
	}
	done := false
	defer func() { a.release(id, done) }()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.timeout)
	defer cancel()
	// Defense in depth: re-evaluate the server-authoritative envelope at exec time.
	act := deriveSafety(claimed)
	if reason := a.policy.violation(act); reason != "" {
		done = true
		a.record(actor, act, audit.DecisionDenied, reason)
		return act, fmt.Errorf("action no longer within policy: %s", reason)
	}
	log := logging.WithCluster(a.log, act.Cluster)
	log.Info("executing approved action", "id", id, "actor", actor, "op", act.Op, "target", target(act))
	// attempting/executed/failed are audited at the executor seam (NewAuditedExecutor);
	// the actor is carried in the context so the record attributes the right approver.
	if err := a.exec.Execute(ContextWithActor(ctx, actor), act); err != nil {
		log.Error("approved action failed", "id", id, "err", err)
		return act, err
	}
	done = true
	log.Info("approved action executed", "id", id)
	return act, nil
}

// Reject drops a pending action and records who did.
func (a *Approvals) Reject(id, actor string) (providers.Action, error) {
	a.mu.Lock()
	e, ok := a.pending[id]
	var err error
	switch {
	case !ok:
		err = fmt.Errorf("%w %q", ErrNoPending, id)
	case e.running:
		err = fmt.Errorf("%w %q: %w", ErrNoPending, id, ErrRunning)
	default:
		delete(a.pending, id)
	}
	a.mu.Unlock()
	if err != nil {
		return providers.Action{}, err
	}
	a.record(actor, e.action, audit.DecisionRejected, "")
	return e.action, nil
}

// Refuse records a decision that was not accepted. It changes nothing.
func (a *Approvals) Refuse(id, actor, reason string) {
	var act providers.Action
	a.mu.Lock()
	if e, ok := a.pending[id]; ok {
		act = e.action
	}
	a.mu.Unlock()
	a.record(actor, act, audit.DecisionDenied, reason)
}

func (a *Approvals) record(actor string, act providers.Action, d audit.Decision, reason string) {
	r := audit.Record{Actor: actor, Op: act.Op, Cluster: act.Cluster, Decision: d, Reason: reason}
	if act.Op != "" {
		r.Target = target(act)
	}
	if err := a.audit.Log(r); err != nil {
		logging.WithCluster(a.log, act.Cluster).Error("audit record not written", "actor", actor, "decision", d, "err", err)
	}
}

// Drain waits for the running actions, or for ctx.
func (a *Approvals) Drain(ctx context.Context) {
	a.mu.Lock()
	idle, running := a.idle, a.running
	a.mu.Unlock()
	if running == 0 {
		return
	}
	select {
	case <-idle:
	case <-ctx.Done():
		a.log.Warn("shutdown: an approved action is still running; its result may not be recorded")
	}
}

func (a *Approvals) gc() {
	for id, e := range a.pending {
		if !e.running && a.now().Sub(e.created) > a.ttl {
			delete(a.pending, id)
		}
	}
}
