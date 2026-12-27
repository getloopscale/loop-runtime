{{/* SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary */}}
{{/*
The delivery identity of the cells (getloopscale/loop-runtime#1094), as a block of init.sh.

One CA, pki-delivery, generated inside OpenBao so its key never leaves it, issues every
certificate of the delivery path: each cell's client certificate and the cell gateway's server
certificate. The gateway trusts this CA alone and takes a leaf issued directly by it, sent with
no intermediate (api/internal/cellgateway/identity.go), which is why there is no intermediate.

A cell's cert-manager asks for its certificate with a token of the cell's own issuer service
account, which OpenBao checks on that cell's JWT mount (jwt-<cell>), against the cell's own
signing keys. The role it lands on may sign only for that cell's SPIFFE ID, so a cell cannot ask
for another's. The keys and issuer of each mount are the environment's (infra/staging/openbao.sh
writes staging's): a mount with no keys accepts no token.
*/}}
{{- define "openbao-init.cellIdentity" -}}
{{- $c := .Values.cellIdentity -}}
{{- if $c.enabled }}
{{- $td := required "cellIdentity.trustDomain is required when cellIdentity.enabled" $c.trustDomain }}
{{- if not $c.cells }}{{ fail "cellIdentity.cells must name at least one cell when cellIdentity.enabled" }}{{ end }}
{{- $ns := $c.namespace }}
    # ---- Cell delivery identity (getloopscale/loop-runtime#1094) ----
    enable_engine "pki-delivery" "pki" "The CA of the cells' delivery identity" "-max-lease-ttl={{ $c.caTTL }}"
    if bao read -field=certificate pki-delivery/cert/ca 2>/dev/null | grep -q 'BEGIN CERTIFICATE'; then
      echo "[INIT] pki-delivery already has its CA, skip"
    else
      echo "[INIT] Generating the CA of pki-delivery (key kept inside OpenBao)"
      bao write -field=certificate pki-delivery/root/generate/internal \
        common_name={{ printf "LoopScale cell delivery CA (%s)" $td | quote }} \
        key_type=ec key_bits=256 ttl={{ $c.caTTL }} >/dev/null
    fi
    # Every role: no_store, so nothing revokes a certificate, and the short lifetime is what ends
    # it; not_after_bound=forbid refuses a request for a not_after past max_ttl, which max_ttl
    # alone does not cap.
    # The gateway's server certificate: server auth only, the gateway Service's names only.
    bao write pki-delivery/roles/cell-gateway \
      server_flag=true client_flag=false code_signing_flag=false email_protection_flag=false \
      allowed_domains={{ printf "%s.%s.svc,%s.%s.svc.cluster.local" $c.gatewayService $ns $c.gatewayService $ns | quote }} \
      allow_bare_domains=true allow_subdomains=false allow_glob_domains=false allow_wildcard_certificates=false \
      allow_localhost=false allow_ip_sans=false allowed_uri_sans="" require_cn=false \
      use_csr_common_name=false use_csr_sans=false key_type=ec key_bits=256 no_store=true \
      ttl={{ $c.certificateTTL }} max_ttl={{ $c.certificateTTL }} not_after_bound=forbid
    printf '%s\n' 'path "pki-delivery/sign/cell-gateway" { capabilities = ["update"] }' > /tmp/policy-cell-gateway-identity.hcl
    write_policy "cell-gateway-identity" "/tmp/policy-cell-gateway-identity.hcl"
    enable_auth "jwt-core" "jwt" "Service account tokens of the core cluster (cell gateway issuer)"
    bao write auth/jwt-core/role/cell-gateway role_type=jwt user_claim=sub \
      bound_subject={{ printf "system:serviceaccount:%s:%s" $ns $c.gatewayIssuerServiceAccount | quote }} \
      bound_audiences={{ printf "vault://%s/%s" $ns $c.gatewayIssuer | quote }} \
      token_policies=cell-gateway-identity token_ttl=10m token_max_ttl=10m token_no_default_policy=true
{{- range $cell := $c.cells }}
{{- if not (regexMatch "^cell-[a-z0-9-]+$" $cell) }}{{ fail (printf "cellIdentity.cells: %q is not a cell ID (cell-[a-z0-9-]+)" $cell) }}{{ end }}
{{- if eq $cell "cell-gateway" }}{{ fail "cellIdentity.cells: cell-gateway is the name of the gateway's server role, so no cell can have it" }}{{ end }}
    # {{ $cell }}: a client certificate naming spiffe://{{ $td }}/cell/{{ $cell }} and nothing else.
    bao write pki-delivery/roles/{{ $cell }} \
      client_flag=true server_flag=false code_signing_flag=false email_protection_flag=false \
      allowed_domains="" allow_bare_domains=false allow_subdomains=false allow_any_name=false \
      allow_localhost=false allow_ip_sans=false enforce_hostnames=true require_cn=false \
      allowed_uri_sans={{ printf "spiffe://%s/cell/%s" $td $cell | quote }} \
      use_csr_common_name=false use_csr_sans=false key_type=ec key_bits=256 no_store=true \
      ttl={{ $c.certificateTTL }} max_ttl={{ $c.certificateTTL }} not_after_bound=forbid
    printf '%s\n' 'path "pki-delivery/sign/{{ $cell }}" { capabilities = ["update"] }' > /tmp/policy-cell-identity-{{ $cell }}.hcl
    write_policy "cell-identity-{{ $cell }}" "/tmp/policy-cell-identity-{{ $cell }}.hcl"
    enable_auth "jwt-{{ $cell }}" "jwt" "Service account tokens of {{ $cell }} (its delivery identity issuer)"
    bao write auth/jwt-{{ $cell }}/role/cell-identity role_type=jwt user_claim=sub \
      bound_subject={{ printf "system:serviceaccount:%s:%s" $ns $c.cellIssuerServiceAccount | quote }} \
      bound_audiences={{ printf "vault://%s/%s" $ns $c.cellIssuer | quote }} \
      token_policies=cell-identity-{{ $cell }} token_ttl=10m token_max_ttl=10m token_no_default_policy=true
{{- end }}
{{- end }}
{{- end -}}
