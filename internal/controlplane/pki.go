// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/frans-hub-io/fastcluster/api/v1beta1"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/pki"
)

const (
	componentCertValidity = 90 * 24 * time.Hour
	// KubeconfigValidity bounds how long a leaked developer kubeconfig works.
	KubeconfigValidity = 24 * time.Hour
	operatorValidity   = 10 * time.Minute

	secretAPIServer         = "apiserver"
	secretControllerManager = "controller-manager"

	// SyncerUser cannot collide with a user of the console: their names start with fastcluster:.
	SyncerUser = "system:fastcluster:syncer"

	controllerManagerUser = "system:kube-controller-manager"
	operatorUser          = "fastcluster-operator"
)

// cas are the certificate authorities, by the key prefix in the PKI Secret.
var cas = []string{"serving-ca", "client-ca", "front-proxy-ca", "webhook-client-ca", "streaming-client-ca"}

// NewPKI returns the data of the Secret with CA keys and the ServiceAccount signing key.
func NewPKI(now time.Time) (map[string][]byte, error) {
	data := map[string][]byte{}
	for _, name := range cas {
		pair, err := pki.NewCA("fastcluster-"+name, now)
		if err != nil {
			return nil, err
		}
		data[name+".crt"], data[name+".key"] = pair.Cert, pair.Key
	}
	private, public, err := pki.NewKey()
	if err != nil {
		return nil, err
	}
	data["sa.key"], data["sa.pub"] = private, public
	return data, nil
}

// CompletePKI reports whether the PKI Secret has every key.
func CompletePKI(data map[string][]byte) bool {
	for _, name := range cas {
		if len(data[name+".crt"]) == 0 || len(data[name+".key"]) == 0 {
			return false
		}
	}
	return len(data["sa.key"]) > 0 && len(data["sa.pub"]) > 0
}

func ca(data map[string][]byte, name string) pki.KeyPair {
	return pki.KeyPair{Cert: data[name+".crt"], Key: data[name+".key"]}
}

// leaf returns the current pair when it is still valid and a new one otherwise.
func leaf(authority, current pki.KeyPair, req pki.Request, now time.Time) (pki.KeyPair, error) {
	if authority.Valid(current, req, now) {
		return current, nil
	}
	return authority.Issue(req, now)
}

// Addresses are the ClusterIPs that certificates, configuration files and flags refer to.
type Addresses struct{ API, DNS, Syncer string }

// APIServerSecret returns the files of the API server, reusing valid certificates from current.
func APIServerSecret(vc *v1beta1.VirtualCluster, s Settings, serviceCIDRs []string, addresses Addresses, trust Trust, root, current map[string][]byte, now time.Time) (map[string][]byte, error) {
	dns, ips, err := servingNames(vc, s, serviceCIDRs, addresses.API)
	if err != nil {
		return nil, err
	}
	serving, err := leaf(ca(root, "serving-ca"), pki.KeyPair{Cert: current["tls.crt"], Key: current["tls.key"]},
		pki.Request{CommonName: "kube-apiserver", DNSNames: dns, IPs: ips, Validity: componentCertValidity, Server: true}, now)
	if err != nil {
		return nil, err
	}
	proxy, err := leaf(ca(root, "front-proxy-ca"), pki.KeyPair{Cert: current["front-proxy-client.crt"], Key: current["front-proxy-client.key"]},
		pki.Request{CommonName: "front-proxy-client", Validity: componentCertValidity}, now)
	if err != nil {
		return nil, err
	}
	// These two authorities sign one certificate each. The client CA would not do: it also signs the developer's.
	webhook, err := leaf(ca(root, "webhook-client-ca"), pki.KeyPair{Cert: current["webhook-client.crt"], Key: current["webhook-client.key"]},
		pki.Request{CommonName: WebhookClient, Validity: componentCertValidity}, now)
	if err != nil {
		return nil, err
	}
	streaming, err := leaf(ca(root, "streaming-client-ca"), pki.KeyPair{Cert: current["streaming-client.crt"], Key: current["streaming-client.key"]},
		pki.Request{CommonName: StreamingClient, Validity: componentCertValidity}, now)
	if err != nil {
		return nil, err
	}
	data := map[string][]byte{
		"webhook-client.crt":     webhook.Cert,
		"webhook-client.key":     webhook.Key,
		"streaming-client.crt":   streaming.Cert,
		"streaming-client.key":   streaming.Key,
		"serving-ca.crt":         root["serving-ca.crt"],
		"tls.crt":                serving.Cert,
		"tls.key":                serving.Key,
		"client-ca.crt":          root["client-ca.crt"],
		"front-proxy-ca.crt":     root["front-proxy-ca.crt"],
		"front-proxy-client.crt": proxy.Cert,
		"front-proxy-client.key": proxy.Key,
		"sa.key":                 root["sa.key"],
		"sa.pub":                 root["sa.pub"],
		authenticationFile:       authenticationConfig(vc, s, addresses, trust, root["serving-ca.crt"], current[authenticationFile]),
	}
	maps.Copy(data, AdmissionFiles(staticDir, net.JoinHostPort(addresses.Syncer, strconv.Itoa(WebhookPort)), root["serving-ca.crt"], webhook, Routed(vc, s)))
	return data, nil
}

// SyncerSecret returns the credentials of the syncer in the virtual cluster and the files of its servers.
func SyncerSecret(vc *v1beta1.VirtualCluster, addresses Addresses, trust Trust, root, current map[string][]byte, now time.Time) (map[string][]byte, error) {
	pair, err := leaf(ca(root, "client-ca"), pki.KeyPair{Cert: current["client.crt"], Key: current["client.key"]},
		pki.Request{CommonName: SyncerUser, Validity: componentCertValidity}, now)
	if err != nil {
		return nil, err
	}
	kubeconfig, err := kubeconfig(vc.Name, "https://"+names.APIHost(vc.Name)+":443", root["serving-ca.crt"], pair)
	if err != nil {
		return nil, err
	}
	serving, err := leaf(ca(root, "serving-ca"), pki.KeyPair{Cert: current["tls.crt"], Key: current["tls.key"]},
		pki.Request{CommonName: names.ComponentSyncer, IPs: []net.IP{net.ParseIP(addresses.Syncer)}, Validity: componentCertValidity, Server: true}, now)
	if err != nil {
		return nil, err
	}
	data := map[string][]byte{
		"client.crt": pair.Cert, "client.key": pair.Key, "kubeconfig": kubeconfig,
		"tls.crt": serving.Cert, "tls.key": serving.Key,
		"webhook-client-ca.crt": root["webhook-client-ca.crt"], "streaming-client-ca.crt": root["streaming-client-ca.crt"],
	}
	maps.Copy(data, trust.Files)
	for _, name := range []string{IssuerFile, KeysFile} {
		if file, ok := current[name]; ok && trust.Keep {
			data[name] = file
		}
	}
	return data, nil
}

// ControllerManagerSecret returns the files of the controller manager.
func ControllerManagerSecret(vc *v1beta1.VirtualCluster, root, current map[string][]byte, now time.Time) (map[string][]byte, error) {
	pair, err := leaf(ca(root, "client-ca"), pki.KeyPair{Cert: current["client.crt"], Key: current["client.key"]},
		pki.Request{CommonName: controllerManagerUser, Validity: componentCertValidity}, now)
	if err != nil {
		return nil, err
	}
	kubeconfig, err := kubeconfig(vc.Name, "https://"+names.APIHost(vc.Name)+":443", root["serving-ca.crt"], pair)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{
		"client.crt":     pair.Cert,
		"client.key":     pair.Key,
		"kubeconfig":     kubeconfig,
		"serving-ca.crt": root["serving-ca.crt"],
		"sa.key":         root["sa.key"],
	}, nil
}

// DeveloperSecret returns the administrator kubeconfig. Nothing in it names the owner.
func DeveloperSecret(vc *v1beta1.VirtualCluster, s Settings, root, current map[string][]byte, now time.Time) (map[string][]byte, error) {
	pair, err := leaf(ca(root, "client-ca"), pki.KeyPair{Cert: current["client.crt"], Key: current["client.key"]},
		pki.Request{CommonName: KubeconfigUser, Organization: []string{AdminGroup}, Validity: KubeconfigValidity}, now)
	if err != nil {
		return nil, err
	}
	kubeconfig, err := kubeconfig(vc.Name, Endpoint(vc, s), root["serving-ca.crt"], pair)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{"client.crt": pair.Cert, "client.key": pair.Key, "kubeconfig": kubeconfig}, nil
}

// OperatorCert returns a short-lived administrator certificate that is never stored.
func OperatorCert(root map[string][]byte, now time.Time) (pki.KeyPair, error) {
	return ca(root, "client-ca").Issue(pki.Request{
		CommonName:   operatorUser,
		Organization: []string{"system:masters"},
		Validity:     operatorValidity,
	}, now)
}

// Endpoint is the URL that developers use.
func Endpoint(vc *v1beta1.VirtualCluster, s Settings) string {
	if hostname := apiHostname(vc, s); hostname != "" {
		return "https://" + hostname
	}
	return "https://" + names.APIHost(vc.Name)
}

// NextRenewal returns the earliest renewal time of the certificates in the given Secrets.
func NextRenewal(secrets ...map[string][]byte) time.Time {
	var next time.Time
	for _, data := range secrets {
		for _, key := range []string{"tls.crt", "client.crt", "front-proxy-client.crt", "webhook-client.crt", "streaming-client.crt"} {
			cert, err := pki.ParseCert(data[key])
			if err != nil {
				continue
			}
			if at := pki.RenewAt(cert); next.IsZero() || at.Before(next) {
				next = at
			}
		}
	}
	return next
}

func servingNames(vc *v1beta1.VirtualCluster, s Settings, serviceCIDRs []string, apiAddress string) ([]string, []net.IP, error) {
	ns := names.SystemNamespace(vc.Name)
	dns := []string{
		names.APIService,
		names.APIService + "." + ns,
		names.APIHost(vc.Name),
		names.APIHost(vc.Name) + "." + ClusterDomain,
		"kubernetes",
		"kubernetes.default",
		"kubernetes.default.svc",
		"kubernetes.default.svc." + ClusterDomain,
		"localhost",
	}
	if hostname := apiHostname(vc, s); hostname != "" {
		dns = append(dns, hostname)
	}
	// Pods connect to the address of the Service.
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP(apiAddress)}
	for _, cidr := range serviceCIDRs {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			return nil, nil, fmt.Errorf("service CIDR: %w", err)
		}
		first := slices.Clone(network.IP)
		first[len(first)-1]++
		ips = append(ips, first)
	}
	return dns, ips, nil
}

func kubeconfig(cluster, server string, servingCA []byte, client pki.KeyPair) ([]byte, error) {
	config := clientcmdapi.NewConfig()
	config.Clusters[cluster] = &clientcmdapi.Cluster{Server: server, CertificateAuthorityData: servingCA}
	config.AuthInfos[cluster] = &clientcmdapi.AuthInfo{ClientCertificateData: client.Cert, ClientKeyData: client.Key}
	config.Contexts[cluster] = &clientcmdapi.Context{Cluster: cluster, AuthInfo: cluster}
	config.CurrentContext = cluster
	return clientcmd.Write(*config)
}

// HashData returns a stable hash of the Secret data that its Pods read only once. The rest changes without a restart.
func HashData(secret *corev1.Secret) string {
	h := sha256.New()
	for _, key := range slices.Sorted(maps.Keys(secret.Data)) {
		if key == authenticationFile || key == IssuerFile || key == KeysFile {
			continue
		}
		fmt.Fprintf(h, "%s\x00%d\x00", key, len(secret.Data[key]))
		h.Write(secret.Data[key])
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}
