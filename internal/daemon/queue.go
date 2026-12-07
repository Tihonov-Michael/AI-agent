package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

const (
	Queued  = "queued"
	Running = "running"
	Done    = "done"
	Failed  = "failed"
)

// Task is one user message waiting for (or having) an answer.
type Task struct {
	ID       int64
	Conv     string // conversation key, e.g. "telegram:12345" or "cli"
	Source   string // interface that created it: "telegram", "http", "cli"
	ReplyTo  string // where the interface wants the answer (Telegram chat id)
	Input    string
	Status   string
	Result   string
	Error    string
	Created  time.Time
	Finished time.Time
}

func (t Task) IsFinished() bool { return t.Status == Done || t.Status == Failed }

// Repo is the task storage (SQLite in production).
type Repo interface {
	Enqueue(ctx context.Context, t Task) (int64, error)
	// Claim takes the oldest queued task whose conversation has no running
	// task, marks it running and returns it; nil if there is none.
	Claim(ctx context.Context) (*Task, error)
	Finish(ctx context.Context, id int64, result, errMsg string) error
	Get(ctx context.Context, id int64) (*Task, error)
	// FailRunning marks every running task as failed (used after a crash).
	FailRunning(ctx context.Context, reason string) (int, error)
}

// TaskRunner executes one task and returns the answer text.
type TaskRunner interface {
	Run(ctx context.Context, t Task) (string, error)
}

type Dispatcher struct {
	Repo    Repo
	Runner  TaskRunner
	Workers int           // parallel tasks (different conversations); default 1
	Timeout time.Duration // per task; default 15 minutes
	Log     *slog.Logger
	// OnDone is called after a task has finished, for delivering the answer.
	OnDone func(ctx context.Context, t Task)
	// Poll is how often idle workers look for new tasks (default 500ms).
	Poll time.Duration

	wake chan struct{}
	once sync.Once
}

func (d *Dispatcher) init() {
	d.once.Do(func() {
		d.wake = make(chan struct{}, 1)
		if d.Workers <= 0 {
			d.Workers = 1
		}
		if d.Timeout <= 0 {
			d.Timeout = 15 * time.Minute
		}
		if d.Poll <= 0 {
			d.Poll = 500 * time.Millisecond
		}
		if d.Log == nil {
			d.Log = slog.New(slog.DiscardHandler)
		}
	})
}

// Submit puts a task into the queue.
func (d *Dispatcher) Submit(ctx context.Context, t Task) (int64, error) {
	d.init()
	if t.Conv == "" || t.Input == "" {
		return 0, errors.New("task needs a conversation and an input")
	}
	t.Status = Queued
	id, err := d.Repo.Enqueue(ctx, t)
	if err != nil {
		return 0, err
	}
	select {
	case d.wake <- struct{}{}:
	default:
	}
	d.Log.Info("task.queued", "task_id", id, "conv", t.Conv, "source", t.Source)
	return id, nil
}

// Wait blocks until the task has finished (or ctx ends) and returns it.
func (d *Dispatcher) Wait(ctx context.Context, id int64) (Task, error) {
	d.init()
	tick := time.NewTicker(d.Poll / 2)
	defer tick.Stop()
	for {
		t, err := d.Repo.Get(ctx, id)
		if err != nil {
			return Task{}, err
		}
		if t == nil {
			return Task{}, fmt.Errorf("no task %d", id)
		}
		if t.IsFinished() {
			return *t, nil
		}
		select {
		case <-ctx.Done():
			return *t, ctx.Err()
		case <-tick.C:
		}
	}
}

// Start launches the workers. Tasks left "running" by a crashed previous
// process are failed first: re-running them could repeat side effects. The
// returned function waits until the workers have stopped (after ctx ends).
func (d *Dispatcher) Start(ctx context.Context) (wait func()) {
	d.init()
	if n, err := d.Repo.FailRunning(ctx, "interrupted by a restart"); err != nil {
		d.Log.Error("task.recover", "error", err.Error())
	} else if n > 0 {
		d.Log.Warn("task.recover", "failed_tasks", n)
	}
	var wg sync.WaitGroup
	for i := 0; i < d.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.worker(ctx)
		}()
	}
	return wg.Wait
}

func (d *Dispatcher) worker(ctx context.Context) {
	for ctx.Err() == nil {
		t, err := d.Repo.Claim(ctx)
		if err != nil {
			if ctx.Err() == nil {
				d.Log.Error("task.claim", "error", err.Error())
			}
		} else if t != nil {
			d.process(ctx, *t)
			continue
		}
		select {
		case <-ctx.Done():
		case <-d.wake:
		case <-time.After(d.Poll):
		}
	}
}

func (d *Dispatcher) process(ctx context.Context, t Task) {
	started := time.Now()
	d.Log.Info("task.start", "task_id", t.ID, "conv", t.Conv, "source", t.Source, "input_chars", len(t.Input))
	rctx, cancel := context.WithTimeout(ctx, d.Timeout)
	result, err := d.run(rctx, t)
	cancel()

	errMsg := ""
	switch {
	case err != nil && ctx.Err() != nil:
		errMsg = "interrupted by shutdown"
	case err != nil:
		errMsg = err.Error()
	}
	// The shutdown must not stop us from recording the outcome.
	fctx := context.WithoutCancel(ctx)
	if ferr := d.Repo.Finish(fctx, t.ID, result, errMsg); ferr != nil {
		d.Log.Error("task.finish", "task_id", t.ID, "error", ferr.Error())
		return
	}
	level := slog.LevelInfo
	if errMsg != "" {
		level = slog.LevelWarn
	}
	d.Log.Log(fctx, level, "task.end", "task_id", t.ID, "conv", t.Conv, "source", t.Source,
		"duration_ms", time.Since(started).Milliseconds(), "result_chars", len(result), "error", errMsg)
	if d.OnDone != nil {
		if done, gerr := d.Repo.Get(fctx, t.ID); gerr == nil && done != nil {
			d.OnDone(fctx, *done)
		}
	}
}

func (d *Dispatcher) run(ctx context.Context, t Task) (result string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return d.Runner.Run(ctx, t)
}

const Schema = `
CREATE TABLE IF NOT EXISTS tasks (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	conv        TEXT NOT NULL,
	source      TEXT NOT NULL,
	reply_to    TEXT NOT NULL DEFAULT '',
	input       TEXT NOT NULL,
	status      TEXT NOT NULL,
	result      TEXT NOT NULL DEFAULT '',
	error       TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL,
	started_at  INTEGER,
	finished_at INTEGER
);
CREATE INDEX IF NOT EXISTS tasks_status ON tasks(status, id);`

// SQLRepo stores tasks in the same SQLite database as the memory.
type SQLRepo struct{ db *sql.DB }

// NewSQLRepo creates the table if needed.
func NewSQLRepo(db *sql.DB) (*SQLRepo, error) {
	if _, err := db.Exec(Schema); err != nil {
		return nil, err
	}
	return &SQLRepo{db: db}, nil
}

func (r *SQLRepo) Enqueue(ctx context.Context, t Task) (int64, error) {
	res, err := r.db.ExecContext(ctx,
		`INSERT INTO tasks(conv, source, reply_to, input, status, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		t.Conv, t.Source, t.ReplyTo, t.Input, Queued, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

const selectTask = `SELECT id, conv, source, reply_to, input, status, result, error, created_at, COALESCE(finished_at, 0) FROM tasks`

func scan(row interface{ Scan(...any) error }) (*Task, error) {
	var t Task
	var created, finished int64
	if err := row.Scan(&t.ID, &t.Conv, &t.Source, &t.ReplyTo, &t.Input, &t.Status, &t.Result, &t.Error, &created, &finished); err != nil {
		return nil, err
	}
	t.Created = time.Unix(created, 0)
	if finished > 0 {
		t.Finished = time.Unix(finished, 0)
	}
	return &t, nil
}

func (r *SQLRepo) Claim(ctx context.Context) (*Task, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	t, err := scan(tx.QueryRowContext(ctx, selectTask+`
		WHERE status = 'queued'
		  AND conv NOT IN (SELECT conv FROM tasks WHERE status = 'running')
		ORDER BY id LIMIT 1`))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = 'running', started_at = ? WHERE id = ?`, time.Now().Unix(), t.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	t.Status = Running
	return t, nil
}

func (r *SQLRepo) Finish(ctx context.Context, id int64, result, errMsg string) error {
	status := Done
	if errMsg != "" {
		status = Failed
	}
	_, err := r.db.ExecContext(ctx,
		`UPDATE tasks SET status = ?, result = ?, error = ?, finished_at = ? WHERE id = ?`,
		status, result, errMsg, time.Now().Unix(), id)
	return err
}

func (r *SQLRepo) Get(ctx context.Context, id int64) (*Task, error) {
	t, err := scan(r.db.QueryRowContext(ctx, selectTask+` WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return t, err
}

func (r *SQLRepo) FailRunning(ctx context.Context, reason string) (int, error) {
	res, err := r.db.ExecContext(ctx,
		`UPDATE tasks SET status = 'failed', error = ?, finished_at = ? WHERE status = 'running'`,
		reason, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}
