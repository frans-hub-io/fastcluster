// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

// Command operator runs the FastCluster operator.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/api/v1beta1"
	"github.com/frans-hub-io/fastcluster/internal/controller"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
)

func main() {
	if err := run(); err != nil {
		ctrl.Log.Error(err, "Operator failed")
		os.Exit(1)
	}
}

func run() error {
	var (
		images      controlplane.Images
		metricsAddr string
		healthAddr  string
		pullPolicy  string
		apiPorts    string
		concurrency int
		settings    controlplane.Settings
		hostCIDRs   string
		consoleURL  string
		lease       string
		hour        time.Duration
		updates     int
		apiGateway  gatewayFlags
		appGateway  gatewayFlags
	)
	flag.StringVar(&images.APIServer, "apiserver-image", "", "kube-apiserver image")
	flag.StringVar(&images.ControllerManager, "controller-manager-image", "", "kube-controller-manager image")
	flag.StringVar(&images.Kine, "kine-image", "", "kine image")
	flag.StringVar(&images.Syncer, "syncer-image", "", "FastCluster image with the syncer")
	flag.StringVar(&images.DNS, "dns-image", "", "CoreDNS image")
	flag.StringVar(&pullPolicy, "syncer-image-pull-policy", "IfNotPresent", "pull policy of the syncer image")
	flag.StringVar(&apiPorts, "host-api-ports", "443,6443", "ports of the host API server that syncers may reach")
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "metrics address")
	flag.StringVar(&healthAddr, "health-probe-bind-address", ":8081", "health probe address")
	flag.StringVar(&hostCIDRs, "host-cidrs", "", "Pod and node ranges of the host, separated by commas; developer Pods never reach them")
	flag.IntVar(&updates, "max-concurrent-updates", 5, "virtual clusters updated at one time")
	flag.StringVar(&lease, "console-lease", "", "Lease that the console renews in the namespace of the operator; no cluster ends for idleness while it is old")
	flag.DurationVar(&hour, "lifetime-hour", time.Hour, "how long an hour of a lifetime lasts, 1m to 1h; less than 1h only to rehearse the end of clusters")
	flag.StringVar(&consoleURL, "console-url", "", "public URL of the console, https only; virtual API servers accept its credentials")
	apiGateway.register("api", "virtual API servers")
	appGateway.register("app", "applications")
	flag.IntVar(&concurrency, "concurrency", 4, "virtual clusters reconciled in parallel")
	options := zap.Options{}
	options.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&options)))

	if images.APIServer == "" || images.ControllerManager == "" || images.Kine == "" || images.Syncer == "" || images.DNS == "" {
		return errors.New("--apiserver-image, --controller-manager-image, --kine-image, --syncer-image and --dns-image are required")
	}
	images.SyncerPullPolicy = corev1.PullPolicy(pullPolicy)
	for _, value := range strings.Split(apiPorts, ",") {
		port, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("--host-api-ports: %w", err)
		}
		settings.HostAPIPorts = append(settings.HostAPIPorts, port)
	}
	if updates < 1 {
		return errors.New("--max-concurrent-updates must be at least 1")
	}
	if hour < time.Minute || hour > time.Hour {
		return errors.New("--lifetime-hour must be 1m to 1h")
	}
	if hour < time.Hour {
		ctrl.Log.Info("REHEARSAL: clusters are deleted long before the time that people chose", "lifetimeHour", hour.String())
	}
	var err error
	if settings.HostCIDRs, err = controlplane.ParseCIDRs(hostCIDRs); err != nil {
		return fmt.Errorf("--host-cidrs: %w", err)
	}
	if settings.ConsoleURL, err = controlplane.ParseConsoleURL(consoleURL); err != nil {
		return fmt.Errorf("--console-url: %w", err)
	}
	if settings.APIGateway, err = controlplane.ParseGateway(apiGateway.listener, apiGateway.domain, apiGateway.pods); err != nil {
		return fmt.Errorf("--api-gateway: %w", err)
	}
	if settings.AppGateway, err = controlplane.ParseGateway(appGateway.listener, appGateway.domain, appGateway.pods); err != nil {
		return fmt.Errorf("--app-gateway: %w", err)
	}
	if err := controlplane.SeparateDomains(settings.APIGateway, settings.AppGateway); err != nil {
		return fmt.Errorf("--api-domain and --app-domain: %w", err)
	}
	namespace, serviceAccount := os.Getenv("POD_NAMESPACE"), os.Getenv("POD_SERVICE_ACCOUNT")
	if namespace == "" || serviceAccount == "" {
		return errors.New("POD_NAMESPACE and POD_SERVICE_ACCOUNT are required")
	}
	settings.OperatorNamespace = namespace

	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), v1beta1.AddToScheme(scheme), gatewayv1.Install(scheme)); err != nil {
		return err
	}
	cacheOptions, err := controller.CacheOptions()
	if err != nil {
		return err
	}
	config, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme:                        scheme,
		Cache:                         cacheOptions,
		Metrics:                       metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress:        healthAddr,
		LeaderElection:                true,
		LeaderElectionID:              "fastcluster-operator",
		LeaderElectionNamespace:       namespace,
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		return err
	}
	if err := (&controller.Reconciler{
		Client:               mgr.GetClient(),
		APIReader:            mgr.GetAPIReader(),
		Images:               images,
		ServiceAccount:       serviceAccount,
		Settings:             settings,
		VirtualClient:        controller.ConnectVirtual,
		VirtualDynamic:       controller.ConnectVirtualDynamic,
		ConsoleLease:         lease,
		LifetimeHour:         hour,
		ServerNow:            controller.ServerTime(mgr.GetClient(), namespace),
		MaxConcurrentUpdates: updates,
		Events:               mgr.GetEventRecorder("fastcluster"),
		Now:                  time.Now,
		Concurrency:          concurrency,
	}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := errors.Join(mgr.AddHealthzCheck("ping", healthz.Ping), mgr.AddReadyzCheck("ping", healthz.Ping)); err != nil {
		return err
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}

// gatewayFlags name a Gateway of the host.
type gatewayFlags struct{ listener, domain, pods string }

func (g *gatewayFlags) register(prefix, target string) {
	flag.StringVar(&g.listener, prefix+"-gateway", "", "Gateway for the addresses of "+target+", as <namespace>/<name>/<listener>")
	flag.StringVar(&g.domain, prefix+"-domain", "", "domain of the addresses of "+target)
	flag.StringVar(&g.pods, prefix+"-gateway-pods", "", "Pods of that Gateway, as <namespace>/<label selector>")
}
