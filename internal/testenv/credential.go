// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package testenv

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"time"

	"k8s.io/apimachinery/pkg/util/uuid"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
)

// Claims returns what the console puts into a credential.
func Claims(consoleURL, clusterUID, subject string, now time.Time, lifetime time.Duration) map[string]any {
	return map[string]any{
		"iss": controlplane.Issuer(consoleURL), "aud": controlplane.Audience(clusterUID), "sub": subject, "groups": []string{"admins"},
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(lifetime).Unix(), "jti": string(uuid.NewUUID()),
	}
}

// Sign plays the console: it returns a JWT with an ES256 signature. The fields in header replace the usual ones.
func Sign(key *ecdsa.PrivateKey, header map[string]any, claims any) (string, error) {
	id, err := controlplane.KeyID(&key.PublicKey)
	if err != nil {
		return "", err
	}
	full := map[string]any{"alg": "ES256", "typ": "JWT", "kid": id}
	for name, value := range header {
		full[name] = value
	}
	text, err := SigningInput(full, claims)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(text))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		return "", err
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return text + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// SigningInput returns the part of a JWT that is signed.
func SigningInput(header, claims any) (string, error) {
	var parts [2]string
	for i, part := range []any{header, claims} {
		data, err := json.Marshal(part)
		if err != nil {
			return "", err
		}
		parts[i] = base64.RawURLEncoding.EncodeToString(data)
	}
	return parts[0] + "." + parts[1], nil
}
