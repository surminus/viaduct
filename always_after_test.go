package viaduct

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sequence records the order resources ran in
type sequence struct {
	mu  sync.Mutex
	ran []string
}

func (s *sequence) add(value string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.ran = append(s.ran, value)
}

func (s *sequence) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]string(nil), s.ran...)
}

// sequencedResource sleeps, then records that it ran
type sequencedResource struct {
	testResourceType
	seq   *sequence
	sleep time.Duration
}

func (s *sequencedResource) Run(_ context.Context, log *Logger) error {
	time.Sleep(s.sleep)
	s.seq.add(s.Value)

	return nil
}

func TestAlwaysAfter(t *testing.T) {
	t.Run("runs after a resource that failed, and the run still fails", func(t *testing.T) {
		m := New()
		a := m.Add(failingRun("a"))
		later := newTestResource("b")
		b := m.Add(later)
		m.AlwaysAfter(b, a)

		report, err := m.Apply(context.Background(), Options{})
		require.ErrorIs(t, err, ErrRunFailed)

		results := byID(report)
		assert.True(t, later.ran.Load())
		assert.Equal(t, StatusSuccess, results[b.ResourceID].Status)
		assert.Empty(t, results[b.ResourceID].Cause)

		failed := report.Failed()
		require.Len(t, failed, 1)
		assert.Equal(t, a.ResourceID, failed[0].ID)
	})

	t.Run("runs after a resource allowed to fail, and the run succeeds", func(t *testing.T) {
		m := New()
		a := m.Add(failingRun("a"))
		m.AllowFailure(a)
		later := newTestResource("b")
		m.AlwaysAfter(m.Add(later), a)

		_, err := m.Apply(context.Background(), Options{})
		require.NoError(t, err)
		assert.True(t, later.ran.Load())
	})

	t.Run("runs once the resource has finished, not before", func(t *testing.T) {
		seq := &sequence{}

		m := New()
		a := m.Add(&sequencedResource{testResourceType: testResourceType{Value: "a"}, seq: seq, sleep: 50 * time.Millisecond})
		b := m.Add(&sequencedResource{testResourceType: testResourceType{Value: "b"}, seq: seq})
		m.AlwaysAfter(b, a)

		report, err := m.Apply(context.Background(), Options{})
		require.NoError(t, err)

		assert.Equal(t, []string{"a", "b"}, seq.all())

		results := byID(report)
		first := results[a.ResourceID]
		assert.False(t, results[b.ResourceID].Start.Before(first.Start.Add(first.Duration)))
	})

	t.Run("runs after a resource whose own dependency failed", func(t *testing.T) {
		m := New()
		x := m.Add(failingRun("x"))
		y := m.Add(newTestResource("y"), x)
		later := newTestResource("z")
		z := m.Add(later)
		m.AlwaysAfter(z, y)

		report, err := m.Apply(context.Background(), Options{})
		require.ErrorIs(t, err, ErrRunFailed)

		results := byID(report)
		assert.Equal(t, StatusDependencyFailed, results[y.ResourceID].Status)
		assert.True(t, later.ran.Load())
		assert.Equal(t, StatusSuccess, results[z.ResourceID].Status)
	})

	t.Run("does not run after a resource that was abandoned", func(t *testing.T) {
		blocked := newBlockingTestResource("a")
		defer blocked.release()

		m := New()
		a := m.Add(blocked)
		later := newTestResource("b")
		b := m.Add(later)
		m.AlwaysAfter(b, a)
		m.AllowFailure(a)
		m.SetResourceTimeout(20 * time.Millisecond)

		report, err := m.Apply(context.Background(), Options{})
		require.ErrorIs(t, err, ErrRunFailed)

		// The abandoned operation may still be running, so running b would
		// break the ordering it asked for
		assert.False(t, later.ran.Load())

		res := byID(report)[b.ResourceID]
		assert.Equal(t, StatusDependencyFailed, res.Status)
		assert.Equal(t, a.ResourceID, res.Cause)
		assert.ErrorContains(t, res.Err, "not started")

		// The abandoned resource is the root, even though it may fail
		failures := collectFailures(report.Final())
		require.Len(t, failures, 1)
		assert.Equal(t, string(a.ResourceID), failures[0].ResourceID)
		assert.Len(t, failures[0].Dependents, 1)
	})

	t.Run("by name, following a rename", func(t *testing.T) {
		m := New()
		a := m.Add(newTestResource("a"))
		b := m.Add(newTestResource("b"))
		c := m.Add(newTestResource("c"))
		m.SetName(a, "first")
		m.SetAlwaysAfter(c, "first")
		m.AlwaysAfter(c, b)
		m.SetName(b, "second")

		require.NoError(t, m.compile())
		assert.Equal(t, []ResourceID{"second", "first"}, c.AlwaysAfter)
		assert.Empty(t, c.DependsOn)
	})

	t.Run("an unknown name is an error", func(t *testing.T) {
		m := New()
		m.SetAlwaysAfter(m.Add(newTestResource("a")), "missing")

		_, err := m.Apply(context.Background(), Options{})
		assert.ErrorIs(t, err, ErrInvalidManifest)
		assert.ErrorContains(t, err, "is ordered after missing, which is not in this manifest")
	})

	t.Run("a resource that is not in the manifest is an error", func(t *testing.T) {
		other := New().Add(newTestResource("x"))

		m := New()
		a := m.Add(newTestResource("a"))
		m.AlwaysAfter(a, other, nil)

		require.Len(t, m.errs, 2)
		assert.ErrorContains(t, m.errs[0], "which is not in this manifest")
		assert.ErrorContains(t, m.errs[1], "nil resource")
	})

	t.Run("a dependency given as both stays a dependency", func(t *testing.T) {
		m := New()
		a := m.AddNamed("a", failingRun("a"))
		b := m.AddNamed("b", newTestResource("b"))
		later := newTestResource("c")
		c := m.Add(later, a)
		m.AlwaysAfter(c, a, b)
		m.SetAlwaysAfter(c, "a")

		report, err := m.Apply(context.Background(), Options{})
		require.ErrorIs(t, err, ErrRunFailed)

		assert.Equal(t, []ResourceID{"a"}, c.DependsOn)
		assert.Equal(t, []ResourceID{"b"}, c.AlwaysAfter)

		assert.False(t, later.ran.Load())
		res := byID(report)[c.ResourceID]
		assert.Equal(t, StatusDependencyFailed, res.Status)
		assert.Equal(t, a.ResourceID, res.Cause)
	})

	t.Run("is in a group like any other resource", func(t *testing.T) {
		m := New()
		a := m.Add(failingRun("a"))
		b := m.Add(newTestResource("b"))
		m.AlwaysAfter(b, a)
		m.Group("g", b)

		report, err := m.Apply(context.Background(), Options{})
		require.ErrorIs(t, err, ErrRunFailed)

		require.Len(t, report.Groups, 1)
		assert.Equal(t, StatusSuccess, report.Groups[0].Status)
	})

	t.Run("is shown separately in the dumped manifest", func(t *testing.T) {
		m := New()
		a := m.AddNamed("a", newTestResource("a"))
		b := m.AddNamed("b", newTestResource("b"))
		c := m.AddNamed("c", newTestResource("c"), a)
		m.AlwaysAfter(c, b)

		code, out := runJSON(t, context.Background(), m, CliFlags{DumpManifest: true})
		assert.Equal(t, 0, code)
		require.NotEmpty(t, out.Manifest)
		t.Cleanup(func() { _ = os.Remove(out.Manifest) })

		content, err := os.ReadFile(out.Manifest)
		require.NoError(t, err)

		var dumped map[string]struct {
			DependsOn   []string
			AlwaysAfter []string
		}
		require.NoError(t, json.Unmarshal(content, &dumped))

		assert.Equal(t, []string{"a"}, dumped[string(c.ResourceID)].DependsOn)
		assert.Equal(t, []string{"b"}, dumped[string(c.ResourceID)].AlwaysAfter)
		assert.Empty(t, dumped[string(b.ResourceID)].AlwaysAfter)
	})
}

func TestAlwaysAfterOnChange(t *testing.T) {
	t.Run("a change in an ordering dependency does not count", func(t *testing.T) {
		m := New()
		dep := m.Add(newTestResource("dep"))
		changed := m.Add(&changingResource{testResourceType{Value: "changed"}})
		follow := newTestResource("follow")
		r := m.Add(follow, dep)
		m.AlwaysAfter(r, changed)
		m.OnChange(r)

		report, err := m.Apply(context.Background(), Options{})
		require.NoError(t, err)

		assert.False(t, follow.ran.Load())
		assert.Equal(t, StatusSkipped, byID(report)[r.ResourceID].Status)
	})

	t.Run("ordering dependencies alone are not enough", func(t *testing.T) {
		m := New()
		changed := m.Add(&changingResource{testResourceType{Value: "changed"}})
		r := m.Add(newTestResource("follow"))
		m.AlwaysAfter(r, changed)
		m.OnChange(r)

		_, err := m.Apply(context.Background(), Options{})
		assert.ErrorIs(t, err, ErrInvalidManifest)
		assert.ErrorContains(t, err, "runs on change but has no dependencies")
	})
}

func TestAlwaysAfterCycle(t *testing.T) {
	t.Run("of ordering edges only", func(t *testing.T) {
		m := New()
		a := m.AddNamed("a", newTestResource("a"))
		b := m.AddNamed("b", newTestResource("b"))
		m.AlwaysAfter(a, b)
		m.AlwaysAfter(b, a)

		assert.EqualError(t, m.compile(), "dependency cycle detected: a -> b -> a")
	})

	t.Run("of both kinds", func(t *testing.T) {
		m := New()
		a := m.AddNamed("a", newTestResource("a"))
		b := m.AddNamed("b", newTestResource("b"), a)
		c := m.AddNamed("c", newTestResource("c"), b)
		m.AlwaysAfter(a, c)

		assert.EqualError(t, m.compile(), "dependency cycle detected: a -> c -> b -> a")
	})

	t.Run("ordered after itself", func(t *testing.T) {
		m := New()
		a := m.AddNamed("a", newTestResource("a"))
		m.SetAlwaysAfter(a, "a")

		assert.EqualError(t, m.compile(), "dependency cycle detected: a -> a")
	})
}

func TestDependencyCheckAlwaysAfter(t *testing.T) {
	t.Run("does not fail when an ordering dependency failed", func(t *testing.T) {
		m := New()
		a := m.Add(newTestResource("a"))
		b := m.Add(newTestResource("b"))
		m.AlwaysAfter(b, a)
		rn := newCompiledRun(t, m)

		rn.record(a, Result{ID: a.ResourceID, Status: StatusFailed, Final: true})

		cause, err := rn.dependencyCheck(context.Background(), b)
		assert.NoError(t, err)
		assert.Empty(t, cause)
	})

	t.Run("stops waiting when the context is cancelled", func(t *testing.T) {
		m := New()
		a := m.Add(newTestResource("a"))
		b := m.Add(newTestResource("b"))
		m.AlwaysAfter(b, a)
		rn := newCompiledRun(t, m)

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(20 * time.Millisecond)
			cancel()
		}()

		cause, err := rn.dependencyCheck(ctx, b)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, cause)
	})
}
