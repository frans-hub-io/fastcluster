// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

// Command signer plays the console in end-to-end tests: it signs a credential with the key of the installation.
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/testenv"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	path := flag.String("key", "", "file "+controlplane.CredentialKeyFile+" of the Secret with the signing key")
	console := flag.String("console-url", "", "public URL of the console")
	uid := flag.String("cluster-uid", "", "UID of the VirtualCluster")
	subject := flag.String("subject", "user:e2e", "user:<name> or robot:<team>/<name>")
	lifetime := flag.Duration("lifetime", 10*time.Minute, "lifetime of the credential")
	flag.Parse()
	file, err := os.ReadFile(*path)
	if err != nil {
		return err
	}
	key, err := controlplane.ParseCredentialKey(file)
	if err != nil {
		return err
	}
	token, err := testenv.Sign(key, nil, testenv.Claims(*console, *uid, *subject, time.Now(), *lifetime))
	if err != nil {
		return err
	}
	fmt.Println(token)
	return nil
}
