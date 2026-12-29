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

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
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
		console     string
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
	flag.StringVar(&console, "console-service-account", "", "ServiceAccount of the console, which may read developer kubeconfigs")
	flag.IntVar(&concurrency, "concurrency", 4, "virtual clusters reconciled in parallel")
	options := zap.Options{}
	options.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&options)))

	if images.APIServer == "" || images.ControllerManager == "" || images.Kine == "" || images.Syncer == "" || images.DNS == "" {
		return errors.New("--apiserver-image, --controller-manager-image, --kine-image, --syncer-image and --dns-image are required")
	}
	images.SyncerPullPolicy = corev1.PullPolicy(pullPolicy)
	var hostAPIPorts []int
	for _, value := range strings.Split(apiPorts, ",") {
		port, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("--host-api-ports: %w", err)
		}
		hostAPIPorts = append(hostAPIPorts, port)
	}
	namespace, serviceAccount := os.Getenv("POD_NAMESPACE"), os.Getenv("POD_SERVICE_ACCOUNT")
	if namespace == "" || serviceAccount == "" {
		return errors.New("POD_NAMESPACE and POD_SERVICE_ACCOUNT are required")
	}

	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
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
		Client:                mgr.GetClient(),
		APIReader:             mgr.GetAPIReader(),
		Images:                images,
		Namespace:             namespace,
		ServiceAccount:        serviceAccount,
		HostAPIPorts:          hostAPIPorts,
		VirtualClient:         controller.ConnectVirtual,
		ConsoleServiceAccount: console,
		Events:                mgr.GetEventRecorder("fastcluster"),
		Now:                   time.Now,
		Concurrency:           concurrency,
	}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := errors.Join(mgr.AddHealthzCheck("ping", healthz.Ping), mgr.AddReadyzCheck("ping", healthz.Ping)); err != nil {
		return err
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}
