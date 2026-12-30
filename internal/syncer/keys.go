// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"os"
	"path/filepath"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
)

// KeyServer publishes the key that signs credentials of the console. The virtual API server asks without a client
// certificate, and a webhook of the developer can point here too: there are two public documents and nothing else.
type KeyServer struct {
	Address, Dir string
}

// Start implements manager.Runnable.
func (s *KeyServer) Start(ctx context.Context) error {
	return serve(ctx, s.Address, s.Dir, &tls.Config{}, s.handler())
}

func (s *KeyServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+controlplane.IssuerPath("{key}"), s.file(controlplane.IssuerFile))
	mux.HandleFunc("GET "+controlplane.KeysPath("{key}"), s.file(controlplane.KeysFile))
	return mux
}

// file reads the document for every request, because a new key comes without a restart. Without a console there is none,
// and a document of another key does not exist.
func (s *KeyServer) file(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := os.ReadFile(filepath.Join(s.Dir, name))
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			log.FromContext(r.Context()).Error(err, "Cannot read the key of the console")
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if !controlplane.DocumentOf(data, r.PathValue("key")) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(data)
	}
}
