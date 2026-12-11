package dashboard

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// fakeOrchestrator is a deterministic in-memory orchestrator.Orchestrator
// for the dashboard tests. Each instance is configured with a behaviour
// (success / fail / hang-until-stop) and records the most-recent Request.
type fakeOrchestrator struct {
	mu          sync.Mutex
	lastRequest orchestrator.Request
	stopCalls   int

	// behaviour controls the StatusUpdate stream sent on Watch.
	//   "success": emit submitted + transferring + succeeded, then close.
	//   "fail":    emit submitted + failed (with err), then close.
	//   "slow":    emit submitted, hold the channel open until Stop is
	//               called or the test cleanup cancels the run.
	//   "watchlost": emit submitted, then close without any terminal
	//               phase, simulating a watch stream dying mid-migration.
	//   "progress":  emit submitted, progressUpdates transferring markers
	//               carrying RAM counters, then succeeded.
	behaviour string

	// progressUpdates is the number of RAM progress markers the "progress"
	// behaviour emits inside the transferring phase.
	progressUpdates int

	// per-run state
	runs map[orchestrator.MigrationID]*fakeRun
}

type fakeRun struct {
	updates chan orchestrator.StatusUpdate
	stop    chan struct{}
}

func newFakeOrchestrator(behaviour string) *fakeOrchestrator {
	return &fakeOrchestrator{behaviour: behaviour, runs: map[orchestrator.MigrationID]*fakeRun{}}
}

func dummyOrchestrator(t *testing.T) *fakeOrchestrator {
	t.Helper()
	return newFakeOrchestrator("success")
}

func slowOrchestrator(t *testing.T) *fakeOrchestrator {
	t.Helper()
	return newFakeOrchestrator("slow")
}

func failingOrchestrator(t *testing.T) *fakeOrchestrator {
	t.Helper()
	return newFakeOrchestrator("fail")
}

// LastRequest returns a snapshot of the Request the orchestrator was last
// asked to Apply. Tests use this to assert on the structured Request shape.
func (f *fakeOrchestrator) LastRequest() orchestrator.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastRequest
}

// StopCalls returns how many times Stop has been invoked. Tests use this to
// verify the dashboard's stop endpoint actually reaches the orchestrator.
func (f *fakeOrchestrator) StopCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopCalls
}

func (f *fakeOrchestrator) Apply(ctx context.Context, req orchestrator.Request) (orchestrator.MigrationID, error) {
	if err := orchestrator.Validate(req); err != nil {
		return "", err
	}
	f.mu.Lock()
	f.lastRequest = req
	id := orchestrator.MigrationID(req.SourceNode + "-" + req.DestNode)
	if id == "-" {
		id = "fake-id"
	}
	run := &fakeRun{updates: make(chan orchestrator.StatusUpdate, 8), stop: make(chan struct{})}
	f.runs[id] = run
	f.mu.Unlock()

	go func() {
		defer close(run.updates)
		run.updates <- orchestrator.StatusUpdate{ID: id, Phase: orchestrator.PhaseSubmitted, When: time.Now()}
		switch f.behaviour {
		case "success":
			run.updates <- orchestrator.StatusUpdate{ID: id, Phase: orchestrator.PhaseTransferring, When: time.Now()}
			run.updates <- orchestrator.StatusUpdate{ID: id, Phase: orchestrator.PhaseSucceeded, When: time.Now()}
		case "fail":
			run.updates <- orchestrator.StatusUpdate{ID: id, Phase: orchestrator.PhaseFailed, When: time.Now(), Error: errors.New("synthetic failure")}
		case "watchlost":
			// Close the stream right after submission with no terminal
			// phase: runOrchestrator must classify this as watch-lost.
			return
		case "progress":
			const ramTotal = 1 << 30
			for i := range f.progressUpdates {
				run.updates <- orchestrator.StatusUpdate{ID: id, Phase: orchestrator.PhaseTransferring, When: time.Now(), RAMTransferred: int64(i+1) * ramTotal / int64(f.progressUpdates), RAMTotal: ramTotal}
			}
			run.updates <- orchestrator.StatusUpdate{ID: id, Phase: orchestrator.PhaseSucceeded, When: time.Now(), RAMTotal: ramTotal}
		case "slow":
			// Block until Stop() or context cancel.
			select {
			case <-run.stop:
				run.updates <- orchestrator.StatusUpdate{ID: id, Phase: orchestrator.PhaseFailed, When: time.Now(), Error: errors.New("stopped")}
			case <-ctx.Done():
				run.updates <- orchestrator.StatusUpdate{ID: id, Phase: orchestrator.PhaseFailed, When: time.Now(), Error: ctx.Err()}
			}
		}
	}()
	return id, nil
}

func (f *fakeOrchestrator) Watch(_ context.Context, id orchestrator.MigrationID) (<-chan orchestrator.StatusUpdate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	run, ok := f.runs[id]
	if !ok {
		return nil, orchestrator.ErrUnknownID
	}
	return run.updates, nil
}

func (f *fakeOrchestrator) Stop(_ context.Context, id orchestrator.MigrationID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopCalls++
	run, ok := f.runs[id]
	if !ok {
		return orchestrator.ErrUnknownID
	}
	// Hold the lock across the select+close: two concurrent Stop() calls
	// would otherwise both fall through to default and double-close.
	select {
	case <-run.stop:
	default:
		close(run.stop)
	}
	return nil
}

func (f *fakeOrchestrator) Resume(_ context.Context, _ orchestrator.MigrationID, _ orchestrator.Request) (bool, error) {
	return false, nil
}

// stubDiscoverer is a no-cluster fake used by the /api/pods, /api/nodes,
// and pod-mode handlers so the dashboard's HTTP layer can be exercised
// without an apiserver. podsErr/nodesErr inject list failures (zero value
// means success, so existing users are unaffected).
type stubDiscoverer struct {
	pods     []orchestrator.PodInfo
	nodes    []orchestrator.NodeInfo
	podsErr  error
	nodesErr error
	// nodeExistsCalls counts NodeExists probes (readyz cache test).
	nodeExistsCalls int
}

func (s *stubDiscoverer) ListKataPods(_ context.Context) ([]orchestrator.PodInfo, error) {
	if s.podsErr != nil {
		return nil, s.podsErr
	}
	return s.pods, nil
}
func (s *stubDiscoverer) ListKataNodes(_ context.Context) ([]orchestrator.NodeInfo, error) {
	if s.nodesErr != nil {
		return nil, s.nodesErr
	}
	return s.nodes, nil
}
func (s *stubDiscoverer) LookupPodNode(_ context.Context, namespace, name string) (string, error) {
	for _, p := range s.pods {
		if p.Namespace == namespace && p.Name == name {
			return p.Node, nil
		}
	}
	return "", fmt.Errorf("pod %s/%s not found: %w", namespace, name, orchestrator.ErrPodNotFound)
}
func (s *stubDiscoverer) NodeExists(_ context.Context) (bool, error) {
	s.nodeExistsCalls++
	if s.nodesErr != nil {
		return false, s.nodesErr
	}
	return len(s.nodes) > 0, nil
}
func (s *stubDiscoverer) LookupNodeInternalIP(_ context.Context, name string) (string, error) {
	for _, n := range s.nodes {
		if n.Name == name {
			return n.InternalIP, nil
		}
	}
	return "", fmt.Errorf("node %s not found: %w", name, orchestrator.ErrNodeNotFound)
}
func (s *stubDiscoverer) LookupSourcePod(ctx context.Context, namespace, name string) (orchestrator.SourcePodInfo, error) {
	node, err := s.LookupPodNode(ctx, namespace, name)
	if err != nil {
		return orchestrator.SourcePodInfo{}, err
	}
	return orchestrator.SourcePodInfo{Node: node}, nil
}
func (s *stubDiscoverer) DeletePod(_ context.Context, _ orchestrator.PodRef) error {
	return nil
}
func (s *stubDiscoverer) OrphanAndDeletePod(_ context.Context, _ orchestrator.PodRef) error {
	return nil
}
