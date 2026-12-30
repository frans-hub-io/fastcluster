// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

// credentials issues every key and certificate of the cluster and reports how to reach it.
func (r *Reconciler) credentials(ctx context.Context, vc *v1alpha1.VirtualCluster, cidrs []string, addresses controlplane.Addresses, now time.Time) (*certificates, error) {
	certs, err := r.syncSecrets(ctx, vc, cidrs, addresses, now)
	if err != nil {
		return nil, err
	}
	vc.Status.Endpoint = controlplane.Endpoint(vc)
	vc.Status.KubeconfigSecret = &corev1.SecretReference{Namespace: names.SystemNamespace(vc.Name), Name: names.KubeconfigSecret}
	return certs, nil
}

type certificates struct {
	root                                                      map[string][]byte
	apiServerHash, controllerManagerHash, syncerHash, dnsHash string
	renewAt                                                   time.Time
}

// syncSecrets creates the CA keys once and issues what the components and the administrator need.
func (r *Reconciler) syncSecrets(ctx context.Context, vc *v1alpha1.VirtualCluster, cidrs []string, addresses controlplane.Addresses, now time.Time) (*certificates, error) {
	root, err := r.liveSecret(ctx, vc, names.PKISecret)
	if err != nil {
		return nil, err
	}
	if root == nil {
		if root, err = controlplane.NewPKI(now); err != nil {
			return nil, err
		}
		// Create, never update: replacing the CA keys would break the whole cluster.
		if err := r.Create(ctx, controlplane.Secret(vc, names.PKISecret, root)); err != nil {
			return nil, err
		}
	} else if !controlplane.CompletePKI(root) {
		return nil, fmt.Errorf("secret %s/%s is incomplete", names.SystemNamespace(vc.Name), names.PKISecret)
	}

	issue := func(name string, build func(current map[string][]byte) (map[string][]byte, error)) (*corev1.Secret, error) {
		current, err := r.liveSecret(ctx, vc, name)
		if err != nil {
			return nil, err
		}
		data, err := build(current)
		if err != nil {
			return nil, fmt.Errorf("secret %s: %w", name, err)
		}
		secret := controlplane.Secret(vc, name, data)
		return secret, r.apply(ctx, secret)
	}
	apiServerName, managerName := controlplane.SecretNames()
	apiServer, err := issue(apiServerName, func(current map[string][]byte) (map[string][]byte, error) {
		return controlplane.APIServerSecret(vc, r.Settings, cidrs, addresses, root, current, now)
	})
	if err != nil {
		return nil, err
	}
	manager, err := issue(managerName, func(current map[string][]byte) (map[string][]byte, error) {
		return controlplane.ControllerManagerSecret(vc, root, current, now)
	})
	if err != nil {
		return nil, err
	}
	kubeconfig, err := issue(names.KubeconfigSecret, func(current map[string][]byte) (map[string][]byte, error) {
		return controlplane.DeveloperSecret(vc, root, current, now)
	})
	if err != nil {
		return nil, err
	}
	syncer, err := issue(names.ComponentSyncer, func(current map[string][]byte) (map[string][]byte, error) {
		return controlplane.SyncerSecret(vc, addresses, root, current, now)
	})
	if err != nil {
		return nil, err
	}
	dns, err := issue(names.ComponentDNS, func(current map[string][]byte) (map[string][]byte, error) {
		return controlplane.DNSSecret(vc, cidrs, addresses, root, current, now)
	})
	if err != nil {
		return nil, err
	}
	return &certificates{
		syncerHash:            controlplane.HashData(syncer),
		dnsHash:               controlplane.HashData(dns),
		root:                  root,
		apiServerHash:         controlplane.HashData(apiServer),
		controllerManagerHash: controlplane.HashData(manager),
		renewAt:               controlplane.NextRenewal(apiServer.Data, manager.Data, kubeconfig.Data, syncer.Data, dns.Data),
	}, nil
}

// liveSecret returns nil data when the Secret does not exist. A stale cache would reissue certificates.
func (r *Reconciler) liveSecret(ctx context.Context, vc *v1alpha1.VirtualCluster, name string) (map[string][]byte, error) {
	secret := &corev1.Secret{}
	err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: names.SystemNamespace(vc.Name), Name: name}, secret)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if secret.Labels[names.LabelClusterUID] != string(vc.UID) {
		return nil, fmt.Errorf("secret %s/%s belongs to another owner", secret.Namespace, name)
	}
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	return secret.Data, nil
}
