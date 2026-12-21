package tahoma

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"regexp"
	"time"

	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	temporallog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

type TemporalSettings struct {
	Address, Namespace, Deployment string
	CA, Cert, Key                  string
	Target, TargetFile             string
}

func temporalSettings(get func(string) string) TemporalSettings {
	return TemporalSettings{
		Address: get("TAHOMA_TEMPORAL_ADDRESS"),
		Target:  get("TAHOMA_TEMPORAL_TARGET"), TargetFile: get("TAHOMA_TEMPORAL_TARGET_FILE"),
		Namespace:  get("TAHOMA_TEMPORAL_NAMESPACE"),
		Deployment: get("TAHOMA_TEMPORAL_DEPLOYMENT"),
		CA:         get("TAHOMA_TEMPORAL_CA"),
		Cert:       get("TAHOMA_TEMPORAL_CERT"),
		Key:        get("TAHOMA_TEMPORAL_KEY"),
	}
}

func (t TemporalSettings) validate() error {
	if t.Address == "" || t.Namespace == "" || !regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`).MatchString(t.Deployment) {
		return errors.New("set TAHOMA_TEMPORAL_ADDRESS, TAHOMA_TEMPORAL_NAMESPACE and a stable TAHOMA_TEMPORAL_DEPLOYMENT (1-64 letters, digits, underscores or hyphens)")
	}
	if (t.Cert != "" || t.Key != "" || t.CA != "") && (t.Cert == "" || t.Key == "" || t.CA == "") {
		return errors.New("set TAHOMA_TEMPORAL_CA, TAHOMA_TEMPORAL_CERT and TAHOMA_TEMPORAL_KEY together")
	}
	return nil
}

// Bind every Worker, probe and publication to the same database. Choose the
// identity on first use, not during migration (the database may be a template).
// A dot cannot occur in an operator-supplied label or a legacy queue suffix.
func schedulerDeployment(ctx context.Context, db DB, label string) (string, error) {
	_, err := db.ExecContext(ctx, `INSERT INTO kv(k,v) VALUES ('scheduler.instance',gen_random_uuid()::text)
		ON CONFLICT (k) DO NOTHING`)
	if err != nil {
		return "", errors.New("cannot initialize scheduler database identity")
	}
	var instance string
	if err := db.QueryRowContext(ctx, `SELECT v::uuid::text FROM kv WHERE k='scheduler.instance'`).Scan(&instance); err != nil {
		return "", errors.New("cannot read scheduler database identity")
	}
	return label + "." + instance, nil
}

func (t TemporalSettings) connect(ctx context.Context, db DB) (client.Client, schedulerTarget, error) {
	target := schedulerTarget{Namespace: t.Namespace}
	if err := t.validate(); err != nil {
		return nil, target, err
	}
	deployment, err := schedulerDeployment(ctx, db, t.Deployment)
	if err != nil {
		return nil, target, err
	}
	target.Deployment = deployment
	return t.dial(ctx, target)
}

func (t TemporalSettings) dial(ctx context.Context, target schedulerTarget) (client.Client, schedulerTarget, error) {
	// SDK diagnostics may contain service error details. Log classified
	// failures at the boundary instead.
	opts := client.Options{HostPort: t.Address, Namespace: t.Namespace,
		Logger: temporallog.NewStructuredLogger(slog.New(slog.DiscardHandler))}
	if t.CA != "" {
		ca := x509.NewCertPool()
		pem, err := os.ReadFile(t.CA)
		if err != nil || !ca.AppendCertsFromPEM(pem) {
			return nil, target, errors.New("invalid Temporal CA")
		}
		cert, err := tls.LoadX509KeyPair(t.Cert, t.Key)
		if err != nil {
			return nil, target, errors.New("invalid Temporal client key pair")
		}
		opts.ConnectionOptions.TLS = &tls.Config{RootCAs: ca, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := client.DialContext(ctx, opts)
	if err != nil {
		return nil, target, errors.New("Temporal dial failed")
	}
	target.Cluster, err = clusterID(ctx, c, t.Namespace)
	if err != nil {
		c.Close()
		return nil, target, err
	}
	return c, target, nil
}

func clusterID(ctx context.Context, c client.Client, ns string) (string, error) {
	resp, err := c.WorkflowService().GetClusterInfo(ctx, &workflowservice.GetClusterInfoRequest{})
	if err != nil || resp.GetClusterId() == "" {
		return "", errors.New("Temporal cluster verification failed")
	}
	desc, err := c.WorkflowService().DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{Namespace: ns})
	if err != nil || desc.GetNamespaceInfo().GetName() != ns {
		return "", errors.New("Temporal namespace verification failed")
	}
	return resp.GetClusterId(), nil
}

func (s *Server) runTemporal(ctx context.Context) {
	pool, err := sql.Open("pgx", s.Set.Database)
	if err != nil {
		s.Log.Error("cannot open scheduler database pool")
		return
	}
	defer pool.Close()
	pool.SetMaxOpenConns(4)
	s.Go("scheduler delivery lag", func() { monitorSchedulerLag(ctx, DB{pool}, s.Log) })
	for ctx.Err() == nil {
		err := s.pollTemporal(ctx, DB{pool})
		if ctx.Err() != nil {
			return
		}
		s.Log.Warn("temporal scheduler offline, retrying", "reason", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
	}
}

func (s *Server) pollTemporal(ctx context.Context, db DB) error {
	c, target, err := s.Set.Temporal.connect(ctx, db)
	if err != nil {
		return err
	}
	defer c.Close()
	var mismatched bool
	err = db.QueryRowContext(ctx, `SELECT provider='temporal' AND (cluster_id,namespace,deployment)<>(?,?,?)
		FROM scheduler_control WHERE singleton`, target.Cluster, target.Namespace, target.Deployment).Scan(&mismatched)
	if err != nil || mismatched {
		return errors.New("cannot confirm scheduler target")
	}
	fatal := make(chan struct{}, 1)
	w := worker.New(c, target.queue(), worker.Options{
		MaxConcurrentActivityExecutionSize: 8,
		WorkerStopTimeout:                  10 * time.Second,
		OnFatalError:                       func(error) { fatal <- struct{}{} },
	})
	a := &schedulerActivities{s, db, target}
	w.RegisterWorkflow(TahomaDispatch)
	w.RegisterWorkflow(TahomaTimer)
	w.RegisterActivity(a)
	w.RegisterWorkflow(TahomaProbe)
	w.RegisterActivity(ProbeActivity)
	if err := w.Start(); err != nil {
		return errors.New("scheduler worker start failed")
	}
	defer w.Stop()
	p := publisher{db: db, c: c, target: target}
	if err := p.rescan(ctx, false); err != nil {
		return errors.New("scheduler rescan failed")
	}
	check := time.NewTicker(15 * time.Second)
	defer check.Stop()
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	publish, stop := context.WithCancel(ctx)
	var result chan error
	defer func() {
		stop()
		if result != nil {
			<-result
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-fatal:
			return errors.New("scheduler worker stopped")
		case <-check.C:
			probe, cancel := context.WithTimeout(ctx, 5*time.Second)
			id, err := clusterID(probe, c, target.Namespace)
			cancel()
			if ctx.Err() != nil {
				return nil
			}
			if err != nil || id != target.Cluster {
				return errors.New("Temporal target unavailable or changed")
			}
			if err := p.health(ctx); err != nil {
				if errors.Is(err, errSchedulerTarget) {
					return err
				}
				s.Log.Warn("temporal scheduler", "reason", err)
			}
		case err := <-result:
			result = nil
			if ctx.Err() != nil {
				return nil
			}
			if err != nil {
				return errors.New("scheduler outbox unavailable")
			}
		case <-poll.C:
			if result == nil {
				result = make(chan error, 1)
				go func(done chan<- error) {
					_, err := p.page(publish, false)
					done <- err
				}(result)
			}
		}
	}
}

func dispatchRetry() *temporal.RetryPolicy {
	return &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: time.Minute}
}

// TahomaDispatch handles native Schedule starts and overdue repairs.
func TahomaDispatch(ctx workflow.Context, ref WakeRef) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout:    30 * time.Second,
		ScheduleToCloseTimeout: 90 * time.Second,
		RetryPolicy:            dispatchRetry(),
	})
	return workflow.ExecuteActivity(ctx, "DispatchDue", ref).Get(ctx, nil)
}

// TahomaTimer keeps timezone data and database reads outside Workflow replay.
func TahomaTimer(ctx workflow.Context, ref WakeRef) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy:         dispatchRetry(),
	})
	for {
		var next int64
		if err := workflow.ExecuteActivity(ctx, "DispatchDue", ref).Get(ctx, &next); err != nil {
			return err
		}
		if next == 0 {
			return nil
		}
		d := time.Unix(next, 0).Sub(workflow.Now(ctx))
		if err := workflow.Sleep(ctx, max(time.Second, d)); err != nil {
			return err
		}
		if workflow.GetInfo(ctx).GetContinueAsNewSuggested() {
			return workflow.NewContinueAsNewError(ctx, TahomaTimer, ref)
		}
	}
}
