// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"

	networkingv1 "k8s.io/api/networking/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

const (
	// KeysPort is where the syncer publishes the key that signs credentials of the console.
	KeysPort = 9444
	// IssuerFile and KeysFile hold them in the Secret of the syncer.
	IssuerFile = "credential-issuer.json"
	KeysFile   = "credential-keys.json"
	// CredentialKeyFile is the private key, as PKCS #8 in PEM, in the Secret that the console mounts.
	CredentialKeyFile = "key.pem"

	authenticationFile = "authentication.yaml"

	// AdminGroup is cluster-admin in every virtual cluster.
	AdminGroup = "fastcluster:admins"
	// KubeconfigUser is the name in the certificate of the Secret kubeconfig. It is the same for every owner.
	KubeconfigUser = "fastcluster:kubeconfig"
)

// Issuer is the name of the console in the tokens that it signs. Nothing connects to it.
func Issuer(consoleURL string) string { return consoleURL + "/credentials" }

// Audience is the name of one virtual cluster in these tokens.
func Audience(clusterUID string) string { return "fastcluster:" + clusterUID }

// IssuerPath and KeysPath are the only documents on KeysPort. An API server asks for keys again only after a signature
// that it cannot check, so a new key needs new addresses: they change the configuration and end the trust in the old key.
func IssuerPath(keyID string) string {
	return "/credentials/" + keyID + "/.well-known/openid-configuration"
}

// KeysPath is described at IssuerPath.
func KeysPath(keyID string) string { return "/credentials/" + keyID + "/keys" }

func keysURL(addresses Addresses, path string) string {
	return "https://" + net.JoinHostPort(addresses.Syncer, strconv.Itoa(KeysPort)) + path
}

// Trust is the public side of the key that signs credentials. The zero value is an installation without a console.
type Trust struct {
	KeyID string
	// Files are the two public documents that the syncer serves.
	Files map[string][]byte
	// Keep leaves a cluster with what it has, because the key cannot be read.
	Keep bool
}

// authenticationConfig says whom the virtual API server accepts. Anonymous access is limited to the probe endpoints.
//
// The rules hold whatever the console signs; docs/design.md, section 19, gives the reason for each.
func authenticationConfig(vc *v1alpha1.VirtualCluster, s Settings, addresses Addresses, trust Trust, servingCA, current []byte) []byte {
	if trust.Keep && len(current) > 0 {
		return current
	}
	// The API server reads a changed file without a restart, except for the part about anonymous access.
	config := `apiVersion: apiserver.config.k8s.io/v1
kind: AuthenticationConfiguration
anonymous:
  enabled: true
  conditions:
  - path: /livez
  - path: /readyz
`
	if trust.KeyID == "" {
		return []byte(config)
	}
	return []byte(config + fmt.Sprintf(`jwt:
- issuer:
    url: %q
    discoveryURL: %q
    certificateAuthority: %q
    audiences: [%q]
  claimValidationRules:
  - expression: "0 <= claims.nbf && claims.nbf <= claims.exp && claims.exp <= 253402300799"
    message: nbf and exp are not two times in order
  - expression: "claims.exp - claims.nbf <= 3600"
    message: the credential lives longer than an hour
  - expression: "!(has(claims.Exp) || has(claims.eXp) || has(claims.exP) || has(claims.EXp) || has(claims.ExP) || has(claims.eXP) || has(claims.EXP) || has(claims.Nbf) || has(claims.nBf) || has(claims.nbF) || has(claims.NBf) || has(claims.NbF) || has(claims.nBF) || has(claims.NBF))"
    message: exp and nbf are written in lower case
  - expression: "claims.sub.matches('^(user:[A-Za-z0-9][A-Za-z0-9._%%+@-]{0,252}|robot:[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?/[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)$')"
    message: the subject is neither a user nor a robot
  - expression: "claims.groups == ['admins']"
    message: the only group is admins
  claimMappings:
    username: {claim: sub, prefix: "fastcluster:"}
    groups: {claim: groups, prefix: "fastcluster:"}
`, Issuer(s.ConsoleURL), keysURL(addresses, IssuerPath(trust.KeyID)), servingCA, Audience(string(vc.UID))))
}

// NewCredentialKey returns the data of the Secret with the key that signs credentials.
func NewCredentialKey() (map[string][]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{CredentialKeyFile: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})}, nil
}

// ParseCredentialKey reads the file that NewCredentialKey wrote.
func ParseCredentialKey(file []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(file)
	if block == nil {
		return nil, errors.New("no PEM block")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("not a P-256 key")
	}
	return key, nil
}

// webKey is a public key as RFC 7517 writes it.
type webKey struct {
	Crv string `json:"crv"`
	Kty string `json:"kty"`
	X   string `json:"x"`
	Y   string `json:"y"`
	Alg string `json:"alg,omitempty"`
	Kid string `json:"kid,omitempty"`
	Use string `json:"use,omitempty"`
}

func newWebKey(key *ecdsa.PublicKey) (webKey, error) {
	point, err := key.Bytes()
	if err != nil {
		return webKey{}, err
	}
	encode := base64.RawURLEncoding.EncodeToString
	out := webKey{Crv: "P-256", Kty: "EC", X: encode(point[1:33]), Y: encode(point[33:])}
	// RFC 7638: these four fields in this order. Both sides derive the key id, so the Secret holds a single file.
	thumbprint, err := json.Marshal(out)
	if err != nil {
		return webKey{}, err
	}
	sum := sha256.Sum256(thumbprint)
	out.Alg, out.Kid, out.Use = "ES256", encode(sum[:]), "sig"
	return out, nil
}

// KeyID returns the thumbprint of the key after RFC 7638.
func KeyID(key *ecdsa.PublicKey) (string, error) {
	out, err := newWebKey(key)
	return out.Kid, err
}

// NewTrust derives everything from the data of the Secret with the key.
func NewTrust(s Settings, addresses Addresses, secret map[string][]byte) (Trust, error) {
	private, err := ParseCredentialKey(secret[CredentialKeyFile])
	if err != nil {
		return Trust{}, err
	}
	key, err := newWebKey(&private.PublicKey)
	if err != nil {
		return Trust{}, err
	}
	keys, err := json.Marshal(map[string]any{"keys": []webKey{key}})
	if err != nil {
		return Trust{}, err
	}
	issuer, err := json.Marshal(map[string]any{
		"issuer": Issuer(s.ConsoleURL), "jwks_uri": keysURL(addresses, KeysPath(key.Kid)), "id_token_signing_alg_values_supported": []string{key.Alg},
		"response_types_supported": []string{"id_token"}, "subject_types_supported": []string{"public"},
	})
	if err != nil {
		return Trust{}, err
	}
	return Trust{KeyID: key.Kid, Files: map[string][]byte{IssuerFile: issuer, KeysFile: keys}}, nil
}

var keyIDForm = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// DocumentOf reports whether one of the two documents belongs to this key.
func DocumentOf(document []byte, keyID string) bool {
	return keyIDForm.MatchString(keyID) &&
		(bytes.Contains(document, []byte(KeysPath(keyID)+`"`)) || bytes.Contains(document, []byte(`"kid":"`+keyID+`"`)))
}

// apiHostname is the name of the virtual API server outside the host cluster, or nothing.
func apiHostname(vc *v1alpha1.VirtualCluster, s Settings) string {
	if vc.Spec.Access.Hostname == "" && s.APIGateway.Enabled() {
		return vc.Name + "." + s.APIGateway.Domain
	}
	return vc.Spec.Access.Hostname
}

// APIRoute publishes the virtual API server on the Gateway for API addresses. It is nil when there is no such Gateway or
// when the administrator publishes this server another way.
func APIRoute(vc *v1alpha1.VirtualCluster, s Settings) *gatewayv1.TLSRoute {
	if vc.Spec.Access.Hostname != "" || !s.APIGateway.Enabled() {
		return nil
	}
	listener := s.APIGateway.Listener
	return &gatewayv1.TLSRoute{
		ObjectMeta: meta(vc, names.SystemNamespace(vc.Name), names.APIService, names.ComponentAPIServer),
		Spec: gatewayv1.TLSRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{
				Namespace: new(gatewayv1.Namespace(listener.Namespace)), Name: gatewayv1.ObjectName(listener.Name),
				SectionName: new(gatewayv1.SectionName(listener.Section)),
			}}},
			Hostnames: []gatewayv1.Hostname{gatewayv1.Hostname(apiHostname(vc, s))},
			Rules: []gatewayv1.TLSRouteRule{{BackendRefs: []gatewayv1.BackendRef{{BackendObjectReference: gatewayv1.BackendObjectReference{
				Name: names.APIService, Port: new(gatewayv1.PortNumber(443)),
			}}}}},
		},
	}
}

// apiGatewayPeers are the senders outside the host cluster's own paths that reach the virtual API server.
func apiGatewayPeers(vc *v1alpha1.VirtualCluster, s Settings) []networkingv1.NetworkPolicyPeer {
	if APIRoute(vc, s) == nil {
		return nil
	}
	return []networkingv1.NetworkPolicyPeer{inNamespace(s.APIGateway.PodNamespace, s.APIGateway.Pods)}
}
