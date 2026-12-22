package tahoma

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"os"
	"regexp"
	"time"

	"go.temporal.io/sdk/client"
	temporallog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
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

func (t TemporalSettings) clientOptions() client.Options {
	// SDK diagnostics may contain service error details. Log classified
	// failures at the boundary instead.
	return client.Options{HostPort: t.Address, Namespace: t.Namespace,
		Logger: temporallog.NewStructuredLogger(slog.New(slog.DiscardHandler))}
}

func (t TemporalSettings) dial(ctx context.Context) (client.Client, error) {
	opts := t.clientOptions()
	if t.CA != "" {
		ca := x509.NewCertPool()
		pem, err := os.ReadFile(t.CA)
		if err != nil || !ca.AppendCertsFromPEM(pem) {
			return nil, errors.New("invalid Temporal CA")
		}
		cert, err := tls.LoadX509KeyPair(t.Cert, t.Key)
		if err != nil {
			return nil, errors.New("invalid Temporal client key pair")
		}
		opts.ConnectionOptions.TLS = &tls.Config{RootCAs: ca, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := client.DialContext(ctx, opts)
	if err != nil {
		return nil, errors.New("Temporal dial failed")
	}
	return c, nil
}

func dispatchRetry() *temporal.RetryPolicy {
	return &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: time.Minute}
}
