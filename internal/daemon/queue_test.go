package daemon

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type runnerFunc func(ctx context.Context, t Task) (string, error)

func (f runnerFunc) Run(ctx context.Context, t Task) (string, error) { return f(ctx, t) }

func start(t *testing.T, d *Dispatcher) {
	t.Helper()
	d.Poll = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	wait := d.Start(ctx)
	t.Cleanup(func() { cancel(); wait() })
}

func waitDone(t *testing.T, d *Dispatcher, id int64) Task {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := d.Wait(ctx, id)
	if err != nil {
		t.Fatalf("task %d: %v", id, err)
	}
	return got
}

func TestTaskRunsAndDelivers(t *testing.T) {
	delivered := make(chan Task, 1)
	d := &Dispatcher{Repo: &MemRepo{}, Runner: runnerFunc(func(_ context.Context, t Task) (string, error) {
		return "echo: " + t.Input, nil
	}), OnDone: func(_ context.Context, t Task) { delivered <- t }}
	start(t, d)
	id, err := d.Submit(context.Background(), Task{Conv: "c", Source: "http", Input: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	got := waitDone(t, d, id)
	if got.Status != Done || got.Result != "echo: hi" {
		t.Fatalf("%+v", got)
	}
	select {
	case dt := <-delivered:
		if dt.ID != id || dt.Result != "echo: hi" {
			t.Fatalf("%+v", dt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnDone was not called")
	}
}

func TestSubmitValidation(t *testing.T) {
	d := &Dispatcher{Repo: &MemRepo{}}
	if _, err := d.Submit(context.Background(), Task{Conv: "", Input: "x"}); err == nil {
		t.Fatal("conversation is required")
	}
	if _, err := d.Submit(context.Background(), Task{Conv: "c"}); err == nil {
		t.Fatal("input is required")
	}
}

func TestOneConversationNeverRunsConcurrently(t *testing.T) {
	var running, maxRunning, otherSeen atomic.Int32
	d := &Dispatcher{Repo: &MemRepo{}, Workers: 4, Runner: runnerFunc(func(_ context.Context, t Task) (string, error) {
		if t.Conv == "same" {
			n := running.Add(1)
			for {
				m := maxRunning.Load()
				if n <= m || maxRunning.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			running.Add(-1)
		} else {
			otherSeen.Add(1)
		}
		return "ok", nil
	})}
	start(t, d)
	var ids []int64
	for i := 0; i < 4; i++ {
		id, _ := d.Submit(context.Background(), Task{Conv: "same", Input: "x"})
		ids = append(ids, id)
	}
	other, _ := d.Submit(context.Background(), Task{Conv: "other", Input: "x"})
	for _, id := range append(ids, other) {
		waitDone(t, d, id)
	}
	if maxRunning.Load() != 1 {
		t.Fatalf("tasks of one conversation ran %d at a time", maxRunning.Load())
	}
	if otherSeen.Load() != 1 {
		t.Fatal("a task of another conversation must still run")
	}
}

func TestOrderWithinConversationIsFIFO(t *testing.T) {
	var mu sync.Mutex
	var order []string
	d := &Dispatcher{Repo: &MemRepo{}, Workers: 3, Runner: runnerFunc(func(_ context.Context, t Task) (string, error) {
		mu.Lock()
		order = append(order, t.Input)
		mu.Unlock()
		return "", nil
	})}
	var last int64
	for _, in := range []string{"1", "2", "3", "4"} {
		last, _ = d.Submit(context.Background(), Task{Conv: "c", Input: in})
	}
	start(t, d)
	waitDone(t, d, last)
	if got := order[0] + order[1] + order[2] + order[3]; got != "1234" {
		t.Fatalf("order %v", order)
	}
}

func TestFailuresAndPanicsAreRecorded(t *testing.T) {
	d := &Dispatcher{Repo: &MemRepo{}, Runner: runnerFunc(func(_ context.Context, t Task) (string, error) {
		switch t.Input {
		case "err":
			return "", errors.New("model is down")
		case "panic":
			panic("boom")
		}
		return "fine", nil
	})}
	start(t, d)
	e, _ := d.Submit(context.Background(), Task{Conv: "a", Input: "err"})
	p, _ := d.Submit(context.Background(), Task{Conv: "b", Input: "panic"})
	ok, _ := d.Submit(context.Background(), Task{Conv: "c", Input: "ok"})
	if got := waitDone(t, d, e); got.Status != Failed || got.Error != "model is down" {
		t.Fatalf("%+v", got)
	}
	if got := waitDone(t, d, p); got.Status != Failed || got.Error != "panic: boom" {
		t.Fatalf("%+v", got)
	}
	if got := waitDone(t, d, ok); got.Status != Done {
		t.Fatalf("the worker must survive failures: %+v", got)
	}
}

func TestTimeout(t *testing.T) {
	d := &Dispatcher{Repo: &MemRepo{}, Timeout: 30 * time.Millisecond, Runner: runnerFunc(func(ctx context.Context, t Task) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})}
	start(t, d)
	id, _ := d.Submit(context.Background(), Task{Conv: "c", Input: "slow"})
	if got := waitDone(t, d, id); got.Status != Failed || got.Error == "" {
		t.Fatalf("%+v", got)
	}
}

func TestRunningTasksAreFailedOnStart(t *testing.T) {
	repo := &MemRepo{}
	id, _ := repo.Enqueue(context.Background(), Task{Conv: "c", Input: "x", Status: Queued})
	repo.Claim(context.Background()) // a previous process died while it was running
	d := &Dispatcher{Repo: repo, Runner: runnerFunc(func(context.Context, Task) (string, error) { return "", nil })}
	start(t, d)
	got := waitDone(t, d, id)
	if got.Status != Failed || got.Error != "interrupted by a restart" {
		t.Fatalf("%+v", got)
	}
}

func TestShutdownMarksInterruptedTask(t *testing.T) {
	repo := &MemRepo{}
	started := make(chan struct{})
	d := &Dispatcher{Repo: repo, Poll: 5 * time.Millisecond, Runner: runnerFunc(func(ctx context.Context, t Task) (string, error) {
		close(started)
		<-ctx.Done()
		return "", ctx.Err()
	})}
	ctx, cancel := context.WithCancel(context.Background())
	wait := d.Start(ctx)
	id, _ := d.Submit(context.Background(), Task{Conv: "c", Input: "x"})
	<-started
	cancel()
	wait()
	got, _ := repo.Get(context.Background(), id)
	if got.Status != Failed || got.Error != "interrupted by shutdown" {
		t.Fatalf("%+v", got)
	}
}

// MemRepo is an in-memory Repo with the same rules as SQLRepo, for tests.
type MemRepo struct {
	mu    sync.Mutex
	tasks []*Task
}

func (r *MemRepo) Enqueue(_ context.Context, t Task) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t.ID = int64(len(r.tasks) + 1)
	t.Created = time.Now()
	r.tasks = append(r.tasks, &t)
	return t.ID, nil
}
func (r *MemRepo) Claim(context.Context) (*Task, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	busy := map[string]bool{}
	for _, t := range r.tasks {
		if t.Status == Running {
			busy[t.Conv] = true
		}
	}
	for _, t := range r.tasks {
		if t.Status == Queued && !busy[t.Conv] {
			t.Status = Running
			c := *t
			return &c, nil
		}
	}
	return nil, nil
}
func (r *MemRepo) Finish(_ context.Context, id int64, result, errMsg string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.tasks[id-1]
	t.Status, t.Result, t.Error = Done, result, errMsg
	if errMsg != "" {
		t.Status = Failed
	}
	return nil
}
func (r *MemRepo) Get(_ context.Context, id int64) (*Task, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id < 1 || int(id) > len(r.tasks) {
		return nil, nil
	}
	c := *r.tasks[id-1]
	return &c, nil
}
func (r *MemRepo) FailRunning(_ context.Context, reason string) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, t := range r.tasks {
		if t.Status == Running {
			t.Status, t.Error = Failed, reason
			n++
		}
	}
	return n, nil
}
