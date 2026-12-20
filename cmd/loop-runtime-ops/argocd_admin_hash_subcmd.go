// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// argocd-admin-hash subcommand: the bcrypt hash Argo CD keeps of its admin password.
package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

const argoCDAdminHashHelpText = `loop-runtime-ops argocd-admin-hash: hash Argo CD's admin password

USAGE:
  printf '%s' "$PASSWORD" | loop-runtime-ops argocd-admin-hash
  printf '%s' "$PASSWORD" | loop-runtime-ops argocd-admin-hash --check <hash>

The password is read from stdin, never from an argument. Without --check it prints the
bcrypt hash Argo CD reads from argocd-secret's admin.password. With --check it exits 0
when <hash> is a hash of the password and 1 when it is not.
`

// Argo CD's own cost for the hash it writes (util/password, bcrypt.DefaultCost).
const argoCDAdminHashCost = bcrypt.DefaultCost

func runArgoCDAdminHash(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	check := ""
	switch {
	case len(args) == 0:
	case len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help"):
		_, _ = io.WriteString(stdout, argoCDAdminHashHelpText)
		return 0
	case len(args) == 2 && args[0] == "--check":
		check = args[1]
	default:
		_, _ = io.WriteString(stderr, "loop-runtime-ops argocd-admin-hash: unexpected arguments\n\n"+argoCDAdminHashHelpText)
		return 2
	}
	raw, err := io.ReadAll(stdin)
	if err != nil {
		fmt.Fprintf(stderr, "loop-runtime-ops argocd-admin-hash: read stdin: %v\n", err)
		return 5
	}
	password := strings.TrimRight(string(raw), "\r\n")
	if password == "" {
		fmt.Fprint(stderr, "loop-runtime-ops argocd-admin-hash: the password on stdin is empty\n")
		return 2
	}
	if check != "" {
		if bcrypt.CompareHashAndPassword([]byte(check), []byte(password)) != nil {
			return 1
		}
		return 0
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), argoCDAdminHashCost)
	if err != nil {
		fmt.Fprintf(stderr, "loop-runtime-ops argocd-admin-hash: %v\n", err)
		return 5
	}
	fmt.Fprintln(stdout, string(hash))
	return 0
}

func runArgoCDAdminHashMain(args []string) int {
	return runArgoCDAdminHash(args, os.Stdin, os.Stdout, os.Stderr)
}
