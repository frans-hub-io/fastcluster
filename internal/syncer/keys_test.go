// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/testenv"
)

const testConsole = "https://console.example.com"

// logBuffer keeps what the API server writes, because only its log says why a token was refused.
type logBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.Write(p)
}

func (b *logBuffer) from(offset int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data.Bytes()[offset:])
}

// trusting is a virtual API server with the files that the operator writes, and the key server of its syncer.
type trusting struct {
	*testing.T
	uid, dir, keys string
	config         *rest.Config
	log            logBuffer
}

// newTrusting starts the API server but not the key server.
func newTrusting(t *testing.T, uid string, s controlplane.Settings, key map[string][]byte) *trusting {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := &trusting{T: t, uid: uid, dir: t.TempDir(), keys: listener.Addr().String()}
	_ = listener.Close()
	a.write(s, key)
	env := &envtest.Environment{}
	server := env.ControlPlane.GetAPIServer()
	server.Err = &a.log
	server.Configure().Set("authentication-config", filepath.Join(a.dir, "authentication.yaml"))
	if a.config, err = env.Start(); err != nil {
		t.Fatalf("%v\n%s", err, a.log.from(0))
	}
	t.Cleanup(func() { _ = env.Stop() })
	return a
}

var testRoot = sync.OnceValues(func() (map[string][]byte, error) { return controlplane.NewPKI(time.Now()) })

// write puts the files of both Secrets into one directory, as the kubelet does: each file changes in one step.
func (a *trusting) write(s controlplane.Settings, key map[string][]byte) {
	a.Helper()
	vc := &v1alpha1.VirtualCluster{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: types.UID(a.uid)}}
	root, err := testRoot()
	if err != nil {
		a.Fatal(err)
	}
	addresses := controlplane.Addresses{API: "127.0.0.1", DNS: "127.0.0.1", Syncer: "127.0.0.1"}
	server, err := controlplane.APIServerSecret(vc, s, []string{"10.0.0.0/24"}, addresses, root, nil, time.Now())
	if err != nil {
		a.Fatal(err)
	}
	files := map[string][]byte{"authentication.yaml": server["authentication.yaml"]}
	if s.ConsoleURL != "" {
		issuer, err := controlplane.IssuerFiles(s, addresses, key)
		if err != nil {
			a.Fatal(err)
		}
		maps.Copy(files, issuer)
	}
	syncer, err := controlplane.SyncerSecret(vc, addresses, nil, root, nil, time.Now())
	if err != nil {
		a.Fatal(err)
	}
	files["tls.crt"], files["tls.key"] = syncer["tls.crt"], syncer["tls.key"]
	for name, data := range files {
		// The port is fixed in a cluster. Here each server needs its own.
		data = bytes.ReplaceAll(data, fmt.Appendf(nil, "127.0.0.1:%d", controlplane.KeysPort), []byte(a.keys))
		// envtest asks here whether the server has started.
		data = bytes.Replace(data, []byte("  - path: /readyz\n"), []byte("  - path: /readyz\n  - path: /healthz\n"), 1)
		temporary := filepath.Join(a.dir, "."+name)
		if err := errors.Join(os.WriteFile(temporary, data, 0o600), os.Rename(temporary, filepath.Join(a.dir, name))); err != nil {
			a.Fatal(err)
		}
	}
}

func (a *trusting) serveKeys() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- (&KeyServer{Address: a.keys, Dir: a.dir}).Start(ctx) }()
	a.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			a.Error(err)
		}
	})
}

func (a *trusting) whoami(token string) (authenticationv1.UserInfo, error) {
	a.Helper()
	config := rest.AnonymousClientConfig(a.config)
	config.BearerToken = token
	clients, err := kubernetes.NewForConfig(config)
	if err != nil {
		a.Fatal(err)
	}
	review, err := clients.AuthenticationV1().SelfSubjectReviews().Create(a.Context(), &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return authenticationv1.UserInfo{}, err
	}
	return review.Status.UserInfo, nil
}

func (a *trusting) accepts(what, token string) {
	a.Helper()
	if _, err := a.whoami(token); err != nil {
		a.Errorf("%s: %v", what, err)
	}
}

// refuses wants status 401 and the reason in the log of the API server.
func (a *trusting) refuses(what, reason, token string) {
	a.Helper()
	offset := len(a.log.from(0))
	if user, err := a.whoami(token); !apierrors.IsUnauthorized(err) {
		a.Errorf("%s: want 401, got %+v %v", what, user, err)
		return
	}
	for range 50 {
		if strings.Contains(a.log.from(offset), reason) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	a.Errorf("%s: no %q in\n%s", what, reason, a.log.from(offset))
}

func (a *trusting) eventually(what, token string) {
	a.Helper()
	var err error
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if _, err = a.whoami(token); err == nil {
			return
		}
	}
	a.Fatalf("%s: %v\n%s", what, err, a.log.from(0))
}

func newKey(t *testing.T) (map[string][]byte, *ecdsa.PrivateKey) {
	t.Helper()
	data, err := controlplane.NewCredentialKey()
	if err != nil {
		t.Fatal(err)
	}
	key, err := controlplane.ParseCredentialKey(data[controlplane.CredentialKeyFile])
	if err != nil {
		t.Fatal(err)
	}
	return data, key
}

func sign(t *testing.T, key *ecdsa.PrivateKey, header map[string]any, claims any) string {
	t.Helper()
	token, err := testenv.Sign(key, header, claims)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

const (
	uidA = "00000000-0000-0000-0000-00000000000a"
	uidB = "00000000-0000-0000-0000-00000000000b"
)

func TestCredentials(t *testing.T) {
	if !haveServers {
		t.Skip("needs API servers")
	}
	secret, key := newKey(t)
	settings := controlplane.Settings{ConsoleURL: testConsole}
	a := newTrusting(t, uidA, settings, secret)
	claims := func(change map[string]any) map[string]any {
		out := testenv.Claims(testConsole, uidA, "user:anna@example.com", time.Now(), 10*time.Minute)
		for name, value := range change {
			if out[name] = value; value == nil {
				delete(out, name)
			}
		}
		return out
	}
	good := claims(nil)
	token := sign(t, key, nil, good)

	admin, err := kubernetes.NewForConfig(a.config)
	if err != nil {
		t.Fatal(err)
	}
	if body, err := admin.RESTClient().Get().AbsPath("/readyz").DoRaw(t.Context()); err != nil {
		t.Errorf("the API server is not ready without the syncer: %v %s", err, body)
	}
	a.refuses("a credential before the syncer answers", "authenticator not initialized", token)
	a.serveKeys()
	a.eventually("a credential after the syncer answers", token)

	user, err := a.whoami(token)
	if err != nil {
		t.Fatal(err)
	}
	if user.Username != "fastcluster:user:anna@example.com" || !slices.Equal(user.Groups, []string{controlplane.AdminGroup, "system:authenticated"}) ||
		!slices.Equal(user.Extra["authentication.kubernetes.io/credential-id"], authenticationv1.ExtraValue{"JTI=" + good["jti"].(string)}) {
		t.Errorf("%+v", user)
	}
	a.accepts("a robot", sign(t, key, nil, claims(map[string]any{"sub": "robot:payments/ci"})))
	now := time.Now().Unix()
	a.accepts("a lifetime of one hour", sign(t, key, nil, claims(map[string]any{"nbf": now, "exp": now + 3600})))

	id, err := controlplane.KeyID(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	_, other := newKey(t)
	otherID, _ := controlplane.KeyID(&other.PublicKey)
	const (
		signature = "failed to verify signature"
		algorithm = "unsupported algorithm"
		tooLong   = "lives longer than an hour"
		lowerCase = "written in lower case"
		subject   = "neither a user nor a robot"
		group     = "the only group is admins"
	)
	for _, c := range []struct {
		name, reason string
		key          *ecdsa.PrivateKey
		header       map[string]any
		claims       any
	}{
		{"another audience", "expected audience", key, nil, claims(map[string]any{"aud": controlplane.Audience(uidB)})},
		{"no audience", "expected audience", key, nil, claims(map[string]any{"aud": nil})},
		{"an expired credential", "token is expired", key, nil, claims(map[string]any{"nbf": now - 700, "exp": now - 100})},
		{"no end", "token is expired", key, nil, claims(map[string]any{"exp": nil})},
		{"a credential of the future", "before the nbf", key, nil, claims(map[string]any{"nbf": now + 600, "exp": now + 1200})},
		{"more than an hour", tooLong, key, nil, claims(map[string]any{"exp": now + 3700})},
		{"a year that starts and ends in the future of iat", tooLong, key, nil, claims(map[string]any{"iat": now + 31536000, "exp": now + 31536600})},
		{"no beginning", "no such key: nbf", key, nil, claims(map[string]any{"nbf": nil})},
		{"a second end", lowerCase, key, nil, json.RawMessage(strings.Replace(raw(t, claims(nil)), "{", fmt.Sprintf(`{"exp":%d,"EXP":%d,`, now+600, now+31536000), 1))},
		{"a second end after the first", lowerCase, key, nil, json.RawMessage(strings.TrimSuffix(raw(t, claims(nil)), "}") + fmt.Sprintf(`,"eXp":%d}`, now+31536000))},
		{"a second beginning", lowerCase, key, nil, json.RawMessage(strings.TrimSuffix(raw(t, claims(map[string]any{"nbf": now + 31536000 - 600, "exp": now + 31536000})), "}") + fmt.Sprintf(`,"NBF":%d}`, now))},
		{"another key", signature, other, nil, good},
		{"another key with the same key id", signature, other, map[string]any{"kid": id}, good},
		{"another key without a key id", signature, other, map[string]any{"kid": ""}, good},
		{"another key inside the token", signature, other, map[string]any{"jwk": json.RawMessage(publicKey(t, other))}, good},
		{"the key id of another key", signature, key, map[string]any{"kid": otherID}, good},
		{"another issuer", "invalid bearer token", key, nil, claims(map[string]any{"iss": "https://other.example.com/credentials"})},
		{"the issuer of ServiceAccount tokens", "invalid bearer token", key, nil, claims(map[string]any{"iss": "https://kubernetes.default.svc.cluster.local"})},
		{"an ES256 signature named RS256", signature, key, map[string]any{"alg": "RS256"}, good},
		{"an ES256 signature named HS256", algorithm, key, map[string]any{"alg": "HS256"}, good},
		{"sub system:masters", subject, key, nil, claims(map[string]any{"sub": "system:masters"})},
		{"sub of the host administrator", subject, key, nil, claims(map[string]any{"sub": "kubeconfig"})},
		{"sub of a user with a colon", subject, key, nil, claims(map[string]any{"sub": "user:system:admin"})},
		{"sub of a user like a robot", subject, key, nil, claims(map[string]any{"sub": "user:payments/ci"})},
		{"sub with a second line", subject, key, nil, claims(map[string]any{"sub": "system:admin\nuser:anna"})},
		{"no sub", "username", key, nil, claims(map[string]any{"sub": nil})},
		{"group system:masters", group, key, nil, claims(map[string]any{"groups": []string{"system:masters"}})},
		{"group system:masters next to admins", group, key, nil, claims(map[string]any{"groups": []string{"admins", "system:masters"}})},
		{"group system:masters as text", group, key, nil, claims(map[string]any{"groups": "system:masters"})},
		{"no groups", "no such key: groups", key, nil, claims(map[string]any{"groups": nil})},
	} {
		a.refuses(c.name, c.reason, sign(t, c.key, c.header, c.claims))
	}

	input := func(alg string) string {
		text, err := testenv.SigningInput(map[string]any{"alg": alg, "typ": "JWT", "kid": id}, good)
		if err != nil {
			t.Fatal(err)
		}
		return text + "."
	}
	a.refuses("alg none without a signature", algorithm, input("none"))
	a.refuses("alg none with the signature", algorithm, input("none")+token[strings.LastIndex(token, ".")+1:])
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	for name, public := range map[string][]byte{
		"PEM": pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), "DER": der, "JWK": publicKey(t, key),
	} {
		text := input("HS256")
		mac := hmac.New(sha256.New, public)
		mac.Write([]byte(strings.TrimSuffix(text, ".")))
		a.refuses("HS256 with the public key as "+name, algorithm, text+base64.RawURLEncoding.EncodeToString(mac.Sum(nil)))
	}
	parts := strings.Split(token, ".")
	a.refuses("changed claims", signature, parts[0]+"."+strings.Split(input("ES256"), ".")[1][:8]+parts[1][8:len(parts[1])-4]+"In0."+parts[2])
	a.accepts("the same credential after all refusals", token)

	// A second cluster of the same installation, which gets its console while it runs.
	b := newTrusting(t, uidB, controlplane.Settings{}, nil)
	ofB := sign(t, key, nil, testenv.Claims(testConsole, uidB, "user:ben", time.Now(), 10*time.Minute))
	b.refuses("a credential without a console", "invalid bearer token", ofB)
	b.serveKeys()
	b.write(settings, secret)
	b.eventually("a credential after the configuration has changed, without a restart", ofB)
	a.refuses("a credential of the second cluster", "expected audience", ofB)
	b.refuses("a credential of the first cluster", "expected audience", token)

	// The administrator has deleted the Secret, and the operator made a new key.
	second, newer := newKey(t)
	fresh := sign(t, newer, nil, claims(nil))
	a.refuses("a new key that has not reached the syncer", signature, fresh)
	a.write(settings, second)
	a.accepts("an old credential until the API server sees a new one", token)
	a.accepts("the new key, at once", fresh)
	a.refuses("the old key", signature, sign(t, key, nil, claims(nil)))
	// The API server remembers for ten seconds that it has accepted a token.
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if _, err := a.whoami(token); err != nil {
			break
		}
	}
	a.refuses("the old credential", signature, token)
}

// TestConsoleCredentials takes what the tests of the console have issued: hack/test.sh of the console runs them.
func TestConsoleCredentials(t *testing.T) {
	path := os.Getenv("FASTCLUSTER_TEST_CREDENTIALS")
	if path == "" || !haveServers {
		t.Skip("runs with the tests of the console")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var issued struct {
		Console, Key string
		Credentials  []struct{ UID, User, Token string }
	}
	if err := json.Unmarshal(data, &issued); err != nil || len(issued.Credentials) != 2 {
		t.Fatal(err, len(issued.Credentials))
	}
	key := map[string][]byte{controlplane.CredentialKeyFile: []byte(issued.Key)}
	for i, credential := range issued.Credentials {
		a := newTrusting(t, credential.UID, controlplane.Settings{ConsoleURL: issued.Console}, key)
		a.serveKeys()
		a.eventually(credential.User, credential.Token)
		user, err := a.whoami(credential.Token)
		if err != nil || user.Username != credential.User || !slices.Contains(user.Groups, controlplane.AdminGroup) {
			t.Errorf("%+v %v", user, err)
		}
		a.refuses("a credential of another cluster", "expected audience", issued.Credentials[1-i].Token)
	}
}

func raw(t *testing.T, claims any) string {
	t.Helper()
	data, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func publicKey(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	files, err := controlplane.IssuerFiles(controlplane.Settings{ConsoleURL: testConsole}, controlplane.Addresses{Syncer: "127.0.0.1"},
		map[string][]byte{controlplane.CredentialKeyFile: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})})
	if err != nil {
		t.Fatal(err)
	}
	var set struct{ Keys []json.RawMessage }
	if err := json.Unmarshal(files[controlplane.KeysFile], &set); err != nil || len(set.Keys) != 1 {
		t.Fatal(err, string(files[controlplane.KeysFile]))
	}
	return set.Keys[0]
}

func TestKeyServerHasTwoPublicDocuments(t *testing.T) {
	secret, _ := newKey(t)
	a := &trusting{T: t, uid: uidA, dir: t.TempDir(), keys: "127.0.0.1:19445"}
	a.write(controlplane.Settings{ConsoleURL: testConsole}, secret)
	root, err := testRoot()
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(root["serving-ca.crt"])
	a.serveKeys()
	do := func(method, path string) (int, string) {
		t.Helper()
		transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
		defer transport.CloseIdleConnections()
		var err error
		for range 50 {
			request, _ := http.NewRequestWithContext(t.Context(), method, "https://"+a.keys+path, strings.NewReader("{}"))
			var response *http.Response
			if response, err = transport.RoundTrip(request); err != nil {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			defer response.Body.Close()
			body, _ := io.ReadAll(response.Body)
			return response.StatusCode, string(body)
		}
		t.Fatal(err)
		return 0, ""
	}
	if code, body := do(http.MethodGet, controlplane.IssuerPath); code != http.StatusOK || !strings.Contains(body, `"issuer":"https://console.example.com/credentials"`) {
		t.Errorf("%d %s", code, body)
	}
	code, body := do(http.MethodGet, controlplane.KeysPath)
	if code != http.StatusOK || strings.Contains(body, `"d"`) || strings.Contains(body, "PRIVATE") {
		t.Errorf("%d %s", code, body)
	}
	for path, want := range map[string]int{
		"/": http.StatusNotFound, "/credentials/": http.StatusNotFound, "/tls.key": http.StatusNotFound, "/credentials/tls.key": http.StatusNotFound,
		"/credentials/keys/..%2f..%2ftls.key": http.StatusNotFound, "/services": http.StatusNotFound,
	} {
		if code, body := do(http.MethodGet, path); code != want || strings.Contains(body, "KEY") {
			t.Errorf("GET %s: %d %s", path, code, body)
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		if code, _ := do(method, controlplane.KeysPath); code != http.StatusMethodNotAllowed {
			t.Errorf("%s: %d", method, code)
		}
	}
	if err := errors.Join(os.Remove(filepath.Join(a.dir, controlplane.IssuerFile)), os.Remove(filepath.Join(a.dir, controlplane.KeysFile))); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{controlplane.IssuerPath, controlplane.KeysPath} {
		if code, _ := do(http.MethodGet, path); code != http.StatusNotFound {
			t.Errorf("without a console %s: %d", path, code)
		}
	}
}
