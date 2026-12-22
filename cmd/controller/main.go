/*
Copyright 2024 Nokia.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

//go:generate apiserver-runtime-gen
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	//"time"

	"github.com/go-logr/logr"
	logf "github.com/henderiw/logger/log"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	invv1 "github.com/sdcio/config-server/apis/inv/v1"
	"github.com/sdcio/config-server/internal/verbosity"
	"github.com/sdcio/config-server/pkg/keyring"
	"github.com/sdcio/config-server/pkg/output/prometheusserver"
	"github.com/sdcio/config-server/pkg/reconcilers"
	_ "github.com/sdcio/config-server/pkg/reconcilers/all"
	"github.com/sdcio/config-server/pkg/reconcilers/ctrlconfig"
	"github.com/sdcio/config-server/pkg/sdc/configsnapshot"
	dsclient "github.com/sdcio/config-server/pkg/sdc/dataserver/client"
	dsmanager "github.com/sdcio/config-server/pkg/sdc/dataserver/manager"
	targetmanager "github.com/sdcio/config-server/pkg/sdc/target/manager"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth" // register auth plugins
	"k8s.io/component-base/logs"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

var (
	schemaBaseDir = "/schemas"
	workspaceDir  = "/workspace"
)

var version = "dev"
var commit = ""

func main() {
	logs.InitLogs()
	defer logs.FlushLogs()

	verbosity.RegisterFlag()
	flag.Parse()

	logVerbosity := verbosity.FromArgs(os.Args[1:])
	level := verbosity.LogLevel(logVerbosity)

	l := logf.NewLogger(&logf.HandlerOptions{Name: "sdc-controller-logger", MinLevel: level, AddSource: false})
	slog.SetDefault(l)
	ctx := logf.IntoContext(context.Background(), l)
	log := logf.FromContext(ctx)

	// controller-runtime logs through logr and client-go through klog, so give
	// them the same handler.
	ctrl.SetLogger(logr.FromSlogHandler(l.Handler()))
	klog.SetSlogLogger(l)

	log.Info("controller bootstrap", "version", version, "commit", commit, "verbosity", logVerbosity)

	// setup controllers
	runScheme := runtime.NewScheme()
	// add the core object to the scheme
	for _, api := range (runtime.SchemeBuilder{
		clientgoscheme.AddToScheme,
		configv1.AddToScheme,
		invv1.AddToScheme,
	}) {
		if err := api(runScheme); err != nil {
			log.Error("cannot add scheme", "err", err)
			os.Exit(1)
		}
	}

	var tlsOpts []func(*tls.Config)
	metricsServerOptions := metricsserver.Options{
		BindAddress:   MetricBindAddress(),
		SecureServing: true,
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.19.1/pkg/metrics/filters#WithAuthenticat
		FilterProvider: filters.WithAuthenticationAndAuthorization,
		// If CertDir, CertName, and KeyName are not specified, controller-runtime will automatically
		// generate self-signed certificates for the metrics server. While convenient for development and testing,
		// this setup is not recommended for production.
		TLSOpts: tlsOpts,
	}

	mgr_options := ctrl.Options{
		Scheme:  runScheme,
		Metrics: metricsServerOptions,
		// Secrets are cached without kubectl's last-applied annotation, which
		// can hold their values; see ctrlconfig.CacheOptions.
		Cache: ctrlconfig.CacheOptions(),
		Controller: config.Controller{
			MaxConcurrentReconciles: 16,
		},
	}
	if port := IsPProfEnabled(); port != nil {
		mgr_options.PprofBindAddress = *port
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), mgr_options)
	if err != nil {
		log.Error("cannot start manager", "err", err)
		os.Exit(1)
	}

	// SchemaServerBaseDir is overwritable via Environment var
	if envDir, found := os.LookupEnv("SDC_SCHEMA_SERVER_BASE_DIR"); found {
		schemaBaseDir = envDir
	}

	// WorkspaceBaseDir is overwritable via Environment var
	if envDir, found := os.LookupEnv("SDC_WORKSPACE_DIR"); found {
		workspaceDir = envDir
	}

	ctrlCfg := &ctrlconfig.ControllerConfig{
		SchemaDir:    schemaBaseDir,
		WorkspaceDir: workspaceDir,
	}

	// KeyRing: loaded from an optional projected Secret volume. A missing mount
	// is not an error here; reconcilers that need a keyring assert it with
	// ctrlCfg.RequireKeyRing during SetupWithManager. A mount that is present
	// but unreadable or malformed is fatal. SetupKeyRing also registers the
	// keyring's FileWatcher on mgr, so rotation is picked up once mgr.Start runs.
	if err := ctrlCfg.SetupKeyRing(ctx, mgr, keyring.Path()); err != nil {
		log.Error("cannot set up keyring", "err", err)
		os.Exit(1)
	}

	if IsLocalDataServerEnabled() {
		// Create the DS connection manager and register it with controller-runtime.
		dsCfg := &dsclient.Config{
			Address: dsclient.GetLocalDataServerAddress(),
			// Insecure/TLS settings etc if needed
		}
		dsConnMgr := dsmanager.New(ctx, dsCfg)
		if err := dsConnMgr.AddToManager(mgr); err != nil {
			log.Error("cannot add dataserver conn manager", "err", err)
			os.Exit(1)
		}
		ctrlCfg.DataServerManager = dsConnMgr
		// mgr.Add -> calls dsConnMgr.Start(ctx)

		// The data-server in this pod keeps its intents in the TargetSnapshot
		// through this service when its cache type is config-server.
		if IsConfigSnapshotEnabled() {
			store, err := configsnapshot.NewStore(mgr.GetClient(), mgr.GetAPIReader(), ctrlCfg.KeyRing())
			if err != nil {
				log.Error("cannot set up config snapshot service", "err", err)
				os.Exit(1)
			}
			if err := configsnapshot.NewServer(configsnapshot.Address(), store).AddToManager(mgr); err != nil {
				log.Error("cannot add config snapshot service", "err", err)
				os.Exit(1)
			}
			ctrlCfg.Snapshots = store
		}

		// Recovery replays the TargetSnapshot.
		tm := targetmanager.NewTargetManager(dsConnMgr, mgr.GetClient(),
			targetmanager.WithKeyRing(ctrlCfg.KeyRing()),
			targetmanager.WithSnapshots(ctrlCfg.Snapshots))
		ctrlCfg.TargetManager = tm

		promserver := prometheusserver.NewServer(&prometheusserver.Config{
			Address:       ":9443",
			TargetManager: tm,
		})
		go func() {
			if err := promserver.Start(ctx); err != nil {
				log.Error("cannot start promerver", "err", err.Error())
				os.Exit(1)
			}
		}()
	}

	for name, reconciler := range reconcilers.Reconcilers {
		log.Info("reconciler", "name", name, "enabled", IsReconcilerEnabled(name))
		if IsReconcilerEnabled(name) {
			_, err := reconciler.SetupWithManager(ctx, mgr, ctrlCfg)
			if err != nil {
				log.Error("cannot add controllers to manager", "err", err.Error())
				os.Exit(1)
			}
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		log.Error("unable to set up health check", "error", err.Error())
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		log.Error("unable to set up ready check", "error", err.Error())
		os.Exit(1)
	}

	log.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		log.Error("problem running manager", "error", err.Error())
		os.Exit(1)
	}
}

func IsPProfEnabled() *string {
	if val, found := os.LookupEnv("PPROF_PORT"); found {
		port, err := strconv.Atoi(val)
		if err != nil {
			return nil
		}
		return ptr.To(fmt.Sprintf("127.0.0.1:%d", port))
	}
	return nil
}

// IsReconcilerEnabled checks if an environment variable `ENABLE_<reconcilerName>` exists
// return "true" if the var is set and is not equal to "false".
func IsReconcilerEnabled(reconcilerName string) bool {
	if val, found := os.LookupEnv(fmt.Sprintf("ENABLE_%s", strings.ToUpper(reconcilerName))); found {
		if strings.ToLower(val) != "false" {
			return true
		}
	}
	return false
}

// IsConfigSnapshotEnabled reports whether the config snapshot service runs. It
// must match the cache type of the data-server: config-server needs it, and
// with any other type the controller writes the TargetSnapshot itself.
func IsConfigSnapshotEnabled() bool {
	return strings.EqualFold(os.Getenv("ENABLE_CONFIG_SNAPSHOT"), "true")
}

func IsLocalDataServerEnabled() bool {
	if val, found := os.LookupEnv("LOCAL_DATASERVER"); found {
		if strings.ToLower(val) == "true" {
			return true
		}
	}
	return false
}

func MetricBindAddress() string {
	if val, found := os.LookupEnv("METRIC_PORT"); found {
		return fmt.Sprintf(":%s", val)
	}
	return ":8443"
}
