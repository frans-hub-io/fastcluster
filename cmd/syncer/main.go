// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

// Command syncer runs the Pods of one virtual cluster on the host.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/syncer"
	"github.com/frans-hub-io/fastcluster/internal/virtualapi"
)

func main() {
	if err := run(); err != nil {
		ctrl.Log.Error(err, "Syncer stopped")
		os.Exit(1)
	}
}

func run() error {
	var (
		c                                   syncer.Cluster
		servers                             syncer.Servers
		kubeconfig, metricsAddr, healthAddr string
		classes                             string
	)
	flag.StringVar(&c.Name, "cluster", "", "name of the VirtualCluster")
	flag.StringVar(&c.UID, "cluster-uid", "", "UID of the VirtualCluster")
	flag.StringVar(&c.APIAddress, "api-address", "", "ClusterIP of the virtual API server")
	flag.StringVar(&c.DNSAddress, "dns-address", "", "ClusterIP of the virtual DNS server")
	flag.StringVar(&c.Domain, "cluster-domain", "cluster.local", "DNS domain of the virtual cluster")
	flag.StringVar(&c.NodeAddress, "node-address", "", "ClusterIP of the syncer Service")
	flag.StringVar(&classes, "storage-classes", "", "allowed host StorageClasses, separated by commas")
	flag.StringVar(&c.DefaultStorageClass, "default-storage-class", "", "the default one of the allowed StorageClasses")
	flag.Func("node-selector", "labels of the host nodes that this cluster may use, as a JSON object", func(s string) error {
		return json.Unmarshal([]byte(s), &c.NodeSelector)
	})
	flag.Func("app-gateway", "Gateway for application addresses on the host, as <namespace>/<name>/<listener>", func(s string) error {
		listener, err := controlplane.ParseListener(s)
		c.AppGateway = &listener
		return err
	})
	flag.StringVar(&c.AppDomain, "app-domain", "", "domain of application addresses")
	flag.Func("app-gateway-pods", "Pods of that Gateway, as a NetworkPolicyPeer in JSON", func(s string) error {
		return json.Unmarshal([]byte(s), &c.GatewayPods)
	})
	flag.StringVar(&servers.Dir, "server-dir", "", "directory with the certificates of the webhook and streaming servers")
	flag.StringVar(&servers.WebhookAddress, "webhook-bind-address", fmt.Sprintf(":%d", controlplane.WebhookPort), "webhook address")
	flag.StringVar(&servers.StreamingAddress, "streaming-bind-address", fmt.Sprintf(":%d", controlplane.StreamingPort), "streaming address")
	flag.StringVar(&servers.KeysAddress, "keys-bind-address", fmt.Sprintf(":%d", controlplane.KeysPort), "address for the public key of console credentials")
	flag.StringVar(&kubeconfig, "virtual-kubeconfig", "", "kubeconfig of the virtual cluster")
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "metrics address")
	flag.StringVar(&healthAddr, "health-probe-bind-address", ":8081", "health probe address")
	options := zap.Options{}
	options.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&options)))
	if c.Name == "" || c.UID == "" || c.APIAddress == "" || c.DNSAddress == "" || c.NodeAddress == "" || servers.Dir == "" || kubeconfig == "" {
		return errors.New("--cluster, --cluster-uid, --api-address, --dns-address, --node-address, --server-dir and --virtual-kubeconfig are required")
	}
	if (c.AppGateway == nil) != (c.AppDomain == "") || (c.AppGateway == nil) != (c.GatewayPods == nil) {
		return errors.New("--app-gateway, --app-domain and --app-gateway-pods belong together")
	}
	c.StorageClasses = strings.FieldsFunc(classes, func(r rune) bool { return r == ',' })
	ctx := ctrl.SetupSignalHandler()

	// Probes answer before the virtual API server exists, so that waiting for it is not a failure.
	var leading atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !leading.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	health := &http.Server{Addr: healthAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := health.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			ctrl.Log.Error(err, "Health server stopped")
			os.Exit(1)
		}
	}()

	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), gatewayv1.Install(scheme)); err != nil {
		return err
	}
	hostConfig, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	hostConfig.QPS, hostConfig.Burst = 50, 100
	virtualConfig, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return err
	}
	virtualConfig = virtualapi.NoRedirects(virtualConfig)
	virtualConfig.QPS, virtualConfig.Burst = 100, 200

	ctrl.Log.Info("Waiting for the host API server")
	if err := syncer.WaitHost(ctx, hostConfig); err != nil {
		return err
	}
	budget := syncer.NewBudget()
	trimmer, err := syncer.NewTrimmer(hostConfig, scheme, c, budget)
	if err != nil {
		return err
	}
	go func() {
		if err := trimmer.Start(ctx); err != nil {
			ctrl.Log.Error(err, "Trimmer stopped")
			os.Exit(1)
		}
	}()

	direct, err := client.New(virtualConfig, client.Options{Scheme: scheme, Mapper: syncer.Mapper()})
	if err != nil {
		return err
	}
	ctrl.Log.Info("Waiting for the virtual API server")
	if err := syncer.Wait(ctx, direct); err != nil {
		return err
	}

	host, err := cluster.New(hostConfig, func(o *cluster.Options) {
		o.Scheme = scheme
		o.Cache = syncer.HostCache(c)
	})
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(virtualConfig, ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress:        "0",
		LeaderElection:                true,
		LeaderElectionID:              names.ComponentSyncer,
		LeaderElectionNamespace:       names.SystemNamespace(c.Name),
		LeaderElectionConfig:          hostConfig,
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		return err
	}
	if _, err := syncer.Setup(mgr, host, c, servers, budget, nil); err != nil {
		return err
	}
	go func() {
		<-mgr.Elected()
		leading.Store(mgr.GetCache().WaitForCacheSync(ctx) && host.GetCache().WaitForCacheSync(ctx))
	}()
	return mgr.Start(ctx)
}
