// Package app assembles and runs the AgeAge daemon.
package app

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"ageage/internal/config"
	"ageage/internal/creds"
	"ageage/internal/cron"
	"ageage/internal/ctl"
	"ageage/internal/matrix"
	"ageage/internal/policy"
	"ageage/internal/store"
)

const Version = "3.0.0"
const (
	// The shutdown and forced-close timeouts together must stay below systemd TimeoutStopSec (30s).
	shutdownTimeout     = 25 * time.Second
	forceCloseTimeout   = 5 * time.Second
	signalReloadTimeout = 30 * time.Second
	periodicGCTimeout   = time.Minute
)

type Options struct {
	Paths             config.InstancePaths
	Logger            *slog.Logger
	GCInterval        time.Duration
	MaxConcurrentRuns int
}

type application struct {
	ctx            context.Context
	paths          config.InstancePaths
	db             *store.Store
	vault          *creds.Vault
	memoryMu       sync.Mutex
	credMu         sync.Mutex
	secrets        secretSet
	log            *slog.Logger
	started        time.Time
	matrix         *matrix.Engine
	matrixIdentity config.MatrixConfig
	scheduler      *cron.Scheduler
	approvals      *policy.ApprovalManager
	asks           askBridge
	gcMu, reloadMu sync.Mutex
	slots          chan struct{}

	stateMu   sync.Mutex
	retiring  map[*snapshot]struct{}
	active    atomic.Pointer[snapshot]
	draining  atomic.Bool
	workers   sync.WaitGroup
	cleanup   sync.WaitGroup
	lastError atomic.Pointer[recentError]
}

type recentError struct {
	At        time.Time `json:"at"`
	Component string    `json:"component"`
	Message   string    `json:"message"`
}

func RunDaemon(ctx context.Context, opts Options) (err error) {
	ctx, stop := shutdownSignals(ctx)
	defer stop()
	hup, stopHUP := reloadSignals()
	defer stopHUP()
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()

	paths := opts.Paths
	if err := paths.EnsureDirectories(); err != nil {
		return err
	}
	lock, err := ctl.AcquireInstanceLock(paths.LockPath())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	db, err := store.Open(paths.DBFile(), paths.StagedDir())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()

	a := &application{
		ctx: lifetime, paths: paths, db: db, started: time.Now().UTC(),
		slots:     make(chan struct{}, positive(opts.MaxConcurrentRuns, 4)),
		approvals: policy.NewApprovalManager(nil),
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	a.log = slog.New(redactHandler{next: logger.Handler(), secrets: &a.secrets})
	slog.SetDefault(a.log)
	a.vault, err = openVault(paths)
	if err != nil {
		return err
	}
	a.registerVaultSecrets()
	a.scheduler = cron.NewScheduler(db, a.executeJob, a.deliverJob)
	initial, err := a.buildSnapshot(ctx, nil, true)
	if err != nil {
		return a.safeConfigError(err)
	}
	a.publish(initial)
	startup := true
	defer func() {
		if startup {
			err = errors.Join(err, initial.close())
		}
	}()
	a.matrixIdentity = initial.cfg.Matrix
	a.matrixIdentity.AccessToken = initial.matrixToken
	if initial.cfg.Matrix.Homeserver != "" {
		a.matrix, err = a.newMatrix(ctx)
		if err != nil {
			return errors.New(a.secrets.scrub(err.Error()))
		}
	}
	server, err := ctl.ListenWithBorrowedLock(paths.SocketPath(), lock, controlHandler{a})
	if err != nil {
		if a.matrix != nil {
			_ = a.matrix.Close(ctx)
		}
		return err
	}

	startup = false
	a.workers.Go(func() { a.background("cron", a.scheduler.Run) })
	if a.matrix != nil {
		a.workers.Go(func() { a.background("matrix", a.matrix.Run) })
	}
	a.workers.Go(func() { a.periodicGC(opts.GCInterval) })
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-hup:
			if done, admitted := a.beginWork(); admitted {
				go func() {
					defer done()
					reloadCtx, cancel := context.WithTimeout(a.ctx, signalReloadTimeout)
					defer cancel()
					if _, err := a.reload(reloadCtx, false, false); err != nil {
						a.report("reload", err)
					}
				}()
			}
		}
	}

	a.stateMu.Lock()
	a.draining.Store(true)
	server.SetDraining()
	a.approvals.SetApproverUsers(nil)
	a.stateMu.Unlock()
	cancel()
	shutdown, finish := context.WithTimeout(context.Background(), shutdownTimeout)
	defer finish()

	if a.matrix != nil {
		err = errors.Join(err, a.matrix.Close(shutdown))
	}
	workerErr := waitGroup(shutdown, &a.workers)
	err = errors.Join(err, workerErr)
	a.retire(a.active.Load())
	if workerErr != nil {
		err = errors.Join(err, a.forceCloseProcesses())
	}
	err = errors.Join(err, waitGroup(shutdown, &a.cleanup))
	err = errors.Join(err, server.Shutdown(shutdown))
	return err
}

func openVault(paths config.InstancePaths) (*creds.Vault, error) {
	if _, err := os.Lstat(paths.MasterKeyFile()); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Lstat(paths.CredentialsFile()); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
	}
	return creds.Open(paths.MasterKeyFile(), paths.CredentialsFile())
}

func (a *application) beginWork() (func(), bool) {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if a.draining.Load() {
		return nil, false
	}
	a.workers.Add(1)
	return a.workers.Done, true
}

func (a *application) requestContext(ctx context.Context) (context.Context, func(), error) {
	done, ok := a.beginWork()
	if !ok {
		return nil, nil, apiError(503, "shutting_down", "Daemon is shutting down.", true)
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(a.ctx, cancel)
	return ctx, func() { stop(); cancel(); done() }, nil
}

func (a *application) periodicGC(interval time.Duration) {
	if interval <= 0 {
		interval = time.Hour
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(a.ctx, periodicGCTimeout)
			_, err := (controlHandler{a}).GC(ctx, ctl.GCRequest{})
			cancel()
			if a.ctx.Err() == nil && err != nil {
				a.report("gc", err)
			}
		}
	}
}

func (a *application) background(component string, run func(context.Context) error) {
	if err := run(a.ctx); err != nil && a.ctx.Err() == nil {
		a.report(component, err)
	}
}

func (a *application) report(component string, err error) {
	message := a.secrets.scrub(err.Error())
	a.lastError.Store(&recentError{time.Now().UTC(), component, message})
	a.log.Warn("Daemon operation failed", "component", component, "error", message)
}

func waitGroup(ctx context.Context, group *sync.WaitGroup) error {
	done := make(chan struct{})
	go func() { group.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func positive(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

func (a *application) forceCloseProcesses() error {
	a.stateMu.Lock()
	snapshots := make([]*snapshot, 0, len(a.retiring))
	for s := range a.retiring {
		snapshots = append(snapshots, s)
	}
	a.stateMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), forceCloseTimeout)
	defer cancel()
	done := make(chan error, len(snapshots))
	for _, s := range snapshots {
		go func() { done <- s.closeProcesses() }()
	}
	var err error
	for range snapshots {
		select {
		case closeErr := <-done:
			err = errors.Join(err, closeErr)
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		}
	}
	return err
}
