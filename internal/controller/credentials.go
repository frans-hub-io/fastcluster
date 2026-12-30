// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

// keyPeriod is how long a deleted signing key may be missing.
const keyPeriod = 30 * time.Second

// credentials issues every key and certificate of the cluster and reports how to reach it.
func (r *Reconciler) credentials(ctx context.Context, vc *v1alpha1.VirtualCluster, cidrs []string, addresses controlplane.Addresses, now time.Time) (*certificates, error) {
	trust, err := r.trust(ctx, addresses)
	if err != nil {
		return nil, err
	}
	certs, err := r.syncSecrets(ctx, vc, cidrs, addresses, trust, now)
	if err != nil {
		return nil, err
	}
	if route := controlplane.APIRoute(vc, r.Settings); route != nil {
		err = r.apply(ctx, route)
	} else {
		err = r.removeAPIRoute(ctx, vc)
	}
	if err != nil {
		return nil, fmt.Errorf("route for the API address: %w", err)
	}
	vc.Status.Endpoint = controlplane.Endpoint(vc, r.Settings)
	vc.Status.CertificateAuthority = certs.root["serving-ca.crt"]
	vc.Status.KubeconfigSecret = &corev1.SecretReference{Namespace: names.SystemNamespace(vc.Name), Name: names.KubeconfigSecret}
	return certs, nil
}

// keepCredentialKey creates the key before the first cluster exists, because the console mounts it, and again after an
// administrator has deleted it. It reports a key that nobody can read.
func (r *Reconciler) keepCredentialKey(ctx context.Context) error {
	wait.UntilWithContext(ctx, func(ctx context.Context) {
		trust, err := r.trust(ctx, controlplane.Addresses{})
		if err != nil {
			log.FromContext(ctx).Error(err, "Cannot keep the key for credentials")
		}
		if trust.Keep {
			r.Events.Eventf(r.self(), nil, corev1.EventTypeWarning, "CredentialKeyDamaged", "Publish", "Secret %s cannot be read, so the clusters keep the key that they have; delete it to get a new key", names.CredentialKeySecret)
		}
	}, keyPeriod)
	return nil
}

// credentialKey returns the data of the Secret with the signing key and creates it when it is missing. It never changes
// an existing one.
func (r *Reconciler) credentialKey(ctx context.Context) (map[string][]byte, error) {
	secret := &corev1.Secret{}
	key := client.ObjectKey{Namespace: r.Settings.OperatorNamespace, Name: names.CredentialKeySecret}
	err := r.APIReader.Get(ctx, key, secret)
	if !apierrors.IsNotFound(err) {
		return secret.Data, err
	}
	data, err := controlplane.NewCredentialKey()
	if err != nil {
		return nil, err
	}
	created := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}, Type: corev1.SecretTypeOpaque, Data: data}
	if err = r.Create(ctx, created); apierrors.IsAlreadyExists(err) {
		// Another cluster was faster. All of them must publish the same key.
		err = r.APIReader.Get(ctx, key, secret)
		return secret.Data, err
	}
	return data, err
}

// trust is what the clusters get to know of the key. A damaged key is no error, because everything else of a cluster, its
// certificates above all, must go on.
func (r *Reconciler) trust(ctx context.Context, addresses controlplane.Addresses) (controlplane.Trust, error) {
	if r.Settings.ConsoleURL == "" {
		return controlplane.Trust{}, nil
	}
	key, err := r.credentialKey(ctx)
	if err != nil {
		return controlplane.Trust{}, err
	}
	trust, err := controlplane.NewTrust(r.Settings, addresses, key)
	if err != nil {
		log.FromContext(ctx).Error(err, "The key for credentials is damaged, delete the Secret to get a new one", "namespace", r.Settings.OperatorNamespace, "secret", names.CredentialKeySecret)
		return controlplane.Trust{Keep: true}, nil
	}
	return trust, nil
}

// removeAPIRoute deletes the route of a cluster that has no address on the Gateway any more.
func (r *Reconciler) removeAPIRoute(ctx context.Context, vc *v1alpha1.VirtualCluster) error {
	route := &gatewayv1.TLSRoute{}
	err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: names.SystemNamespace(vc.Name), Name: names.APIService}, route)
	if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
		return nil
	}
	if err != nil || route.Labels[names.LabelClusterUID] != string(vc.UID) {
		return err
	}
	return client.IgnoreNotFound(r.Delete(ctx, route, client.Preconditions{UID: &route.UID}))
}

type certificates struct {
	root                                                      map[string][]byte
	apiServerHash, controllerManagerHash, syncerHash, dnsHash string
	renewAt                                                   time.Time
}

// syncSecrets creates the CA keys once and issues what the components and the administrator need.
func (r *Reconciler) syncSecrets(ctx context.Context, vc *v1alpha1.VirtualCluster, cidrs []string, addresses controlplane.Addresses, trust controlplane.Trust, now time.Time) (*certificates, error) {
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
		return controlplane.APIServerSecret(vc, r.Settings, cidrs, addresses, trust, root, current, now)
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
		return controlplane.DeveloperSecret(vc, r.Settings, root, current, now)
	})
	if err != nil {
		return nil, err
	}
	syncer, err := issue(names.ComponentSyncer, func(current map[string][]byte) (map[string][]byte, error) {
		return controlplane.SyncerSecret(vc, addresses, trust, root, current, now)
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
