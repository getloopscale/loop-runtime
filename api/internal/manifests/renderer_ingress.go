// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"fmt"

	"strings"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// buildService creates a Service resource for an app.
func buildService(ri renderScope, app AppManifestInput, port int) k8sService {
	ns := ri.ns
	labels := commonLabels(ri, app)
	resName := resourceName(ri.ProjectID, app.Name)

	return k8sService{
		APIVersion: "v1",
		Kind:       "Service",
		Metadata: k8sMetadata{
			Name:      resName,
			Namespace: ns,
			Labels:    labels,
		},
		Spec: k8sServiceSpec{
			// Selector matches the project-scoped `app` label so pods of
			// another project (e.g., a different `api`) are never picked
			// up. Achado #17 fix.
			Selector: map[string]string{"app": resName},
			Ports: []k8sServicePort{
				{Port: port, TargetPort: port, Protocol: "TCP"},
			},
		},
	}
}

// An app route references only Middlewares of its own namespace, so it keeps working once the
// cells' Traefik stops following references across namespaces (#1324).
//
// The cells' rate limit (infra/helm/traefik/middlewares.yaml: 100 requests a second and a
// burst of 200 per client, keyed as #393 describes, #677) is not a route Middleware: the cell's
// websecure entry point puts it in front of every route it serves (values-cell.yaml). Traefik
// builds one limiter per route from it, so each route counts its own requests, as when the
// routes named it; and each Traefik pod keeps its own counters in memory, so a cell with two
// pods admits up to twice that.
//
// Each route references its app's body cap (#678), a buffering middleware rendered beside the
// route (buildBodyLimit), so it reaches the cell with the route and never after it: Traefik
// disables a route whose middleware does not exist. The entry point's rate limit runs before
// it, so a flood is refused before a body is buffered.
//
// No other middleware: one that sets headers would replace the per-request CSP nonce apps
// send (#59), and the cells' body-limit buffers the whole response, which would hold a
// streamed answer until it ends.

// The route of an app that scales to zero leads to InterceptorService, an ExternalName Service
// of the environment's namespace whose external name is the KEDA HTTP interceptor
// (keda-add-ons-http 0.16.0 names its proxy Service keda-add-ons-http-interceptor-proxy, in
// the keda namespace). The admission policies admit an ExternalName Service in a tenant
// namespace only with this name and this external name. The name has no hyphen, so no app's
// Service, whose name is <project>-<app...>, can take it.
const (
	InterceptorService      = "interceptor"
	InterceptorExternalName = "keda-add-ons-http-interceptor-proxy.keda.svc.cluster.local"
	InterceptorPort         = 8080
)

// The route of a paused app leads to PausedService, an ExternalName Service of the environment's
// namespace whose external name is the paused responder of the cell
// (charts/loop-runtime-admission-policies, templates/cell-paused-responder.yaml), which answers
// every request with the paused page. The admission policies admit it with this name and this
// external name only. Like InterceptorService, the name has no hyphen.
const (
	PausedService      = "paused"
	PausedExternalName = "loop-runtime-paused.loop-runtime-system.svc.cluster.local"
	PausedPort         = 8080
)

// environmentLabels are the labels of an object the renderer writes once for the whole
// environment, not for one app.
func environmentLabels(ri renderScope) map[string]string {
	return map[string]string{
		"app.kubernetes.io/managed-by":         "loop-runtime",
		"runtime.getloopscale.com/tenant":      ri.TenantID,
		"runtime.getloopscale.com/project":     ri.ProjectID,
		"runtime.getloopscale.com/environment": ri.Environment,
	}
}

// buildEnvironmentRouting is what the routes of the environment share, each written once
// however many apps use it: the interceptor's Service when an app scales to zero, and the
// paused Service when the environment has a server.
func buildEnvironmentRouting(ri renderScope) ([]string, error) {
	var docs docSet
	for _, app := range ri.Apps {
		if app.Type == ServiceTypeWorker || !isScaleToZero(app.Autoscaling) {
			continue
		}
		docs.add(k8sExternalNameService{
			APIVersion: "v1",
			Kind:       "Service",
			Metadata:   k8sMetadata{Name: InterceptorService, Namespace: ri.ns, Labels: environmentLabels(ri)},
			Spec: k8sExternalNameServiceSpec{
				Type:         "ExternalName",
				ExternalName: InterceptorExternalName,
				Ports:        []k8sServicePort{{Port: InterceptorPort, TargetPort: InterceptorPort, Protocol: "TCP"}},
			},
		})
		break
	}
	for _, app := range ri.Apps {
		if app.Type == ServiceTypeWorker {
			continue
		}
		docs.add(k8sExternalNameService{
			APIVersion: "v1",
			Kind:       "Service",
			Metadata:   k8sMetadata{Name: PausedService, Namespace: ri.ns, Labels: environmentLabels(ri)},
			Spec: k8sExternalNameServiceSpec{
				Type:         "ExternalName",
				ExternalName: PausedExternalName,
				Ports:        []k8sServicePort{{Port: PausedPort, TargetPort: PausedPort, Protocol: "TCP"}},
			},
		})
		break
	}
	return docs.result()
}

// bodyLimitName is the name of an app's body-limit middleware, in the app's namespace.
func bodyLimitName(resName string) string { return resName + "-body-limit" }

// RouteHeader is the request header the interceptor picks an app's InterceptorRoute by. The
// app's route Middleware writes it at the edge, over any value the client sent, after Traefik
// matched the host; its value is RouteHeaderValue of the route.
const RouteHeader = "X-LoopScale-Route"

// routeHeaderMiddlewareName names the Middleware that writes an app's route header.
func routeHeaderMiddlewareName(resName string) string { return resName + "-route" }

// appRouteMiddlewares is what every route of an app references. A route to the interceptor
// ends with the app's route header Middleware.
func appRouteMiddlewares(ri renderScope, app AppManifestInput, resName string) []traefikRouteMiddleware {
	var mws []traefikRouteMiddleware
	if ri.AppRequestBodyLimit != NoRequestBodyLimit {
		mws = append(mws, traefikRouteMiddleware{Name: bodyLimitName(resName), Namespace: ri.ns})
	}
	if isScaleToZero(app.Autoscaling) {
		mws = append(mws, traefikRouteMiddleware{Name: routeHeaderMiddlewareName(resName), Namespace: ri.ns})
	}
	return mws
}

// buildRouteHeader is the Middleware that writes the app's route header for the interceptor,
// replacing a value the client sent (Traefik sets each custom request header). Nil for an app
// that does not scale to zero: no route of it reaches the interceptor.
func buildRouteHeader(ri renderScope, app AppManifestInput, resName string) *traefikMiddleware {
	if !isScaleToZero(app.Autoscaling) {
		return nil
	}
	return &traefikMiddleware{
		APIVersion: "traefik.io/v1alpha1",
		Kind:       "Middleware",
		Metadata: k8sMetadata{
			Name:      routeHeaderMiddlewareName(resName),
			Namespace: ri.ns,
			Labels:    commonLabels(ri, app),
		},
		Spec: traefikMiddlewareSpec{Headers: &traefikHeaders{CustomRequestHeaders: map[string]string{
			RouteHeader: RouteHeaderValue(ri.ns, InterceptorRouteName(ri.ProjectID, app.Name)),
		}}},
	}
}

// buildBodyLimit is the app's body cap: Traefik buffers the request and answers 413 to a body
// over the plan's cap, on its Content-Length before reading it when it has one. Past 1 MiB
// (memRequestBodyBytes) the buffered body goes to the edge pod's disk. The response is not
// buffered (disableResponseBuffer, Traefik v3.8.0), so Server-Sent Events and token streams
// reach the client as the app writes them. Nil for a plan with no cap.
func buildBodyLimit(ri renderScope, app AppManifestInput, resName string) *traefikMiddleware {
	if ri.AppRequestBodyLimit == NoRequestBodyLimit {
		return nil
	}
	return &traefikMiddleware{
		APIVersion: "traefik.io/v1alpha1",
		Kind:       "Middleware",
		Metadata: k8sMetadata{
			Name:      bodyLimitName(resName),
			Namespace: ri.ns,
			Labels:    commonLabels(ri, app),
		},
		Spec: traefikMiddlewareSpec{Buffering: &traefikBuffering{
			MaxRequestBodyBytes:   ri.AppRequestBodyLimit,
			DisableResponseBuffer: true,
		}},
	}
}

// buildIngressResources generates a Certificate CR and IngressRoute for TLS.
// cert-manager issues a Let's Encrypt certificate via the ClusterIssuer.
// The IngressRoute references the certificate secret for TLS termination.
// Hostname format: {app}-{env}.{project}.{tenant}.{baseDomain}
func buildIngressResources(ri renderScope, app AppManifestInput, port int) ([]string, error) {
	ns := ri.ns
	labels := commonLabels(ri, app)
	resName := resourceName(ri.ProjectID, app.Name)
	hostname := appHostname(ri.TenantID, ri.ProjectID, app.Name, ri.Environment, ri.BaseDomain)
	// Cert + IngressRoute names use the project-scoped resource name so two
	// projects with same app name don't share a cert secret (Achado #17).
	//
	// #277: the name comes from naming.AppCertSecretName, not from a local Sprintf. The
	// exposure controller must look up exactly this Secret, and deriving the same name with
	// two different formulas is what kept every ExposedRoute Pending for 27 days.
	tlsSecretName, certErr := naming.AppCertSecretName(ri.ProjectID, app.Name)
	if certErr != nil {
		// Fail loud: an invalid name here would produce a Certificate the controller
		// never finds — exactly the silent failure mode of #277.
		return nil, fmt.Errorf("render: cert secret name for %s/%s: %w", ri.ProjectID, app.Name, certErr)
	}

	cert := certManagerCertificate{
		APIVersion: "cert-manager.io/v1",
		Kind:       "Certificate",
		Metadata: k8sMetadata{
			Name:      tlsSecretName,
			Namespace: ns,
			Labels:    labels,
		},
		Spec: certManagerCertificateSpec{
			SecretName: tlsSecretName,
			IssuerRef: certIssuerRef{
				Name: ri.clusterIssuerName(),
				Kind: "ClusterIssuer",
			},
			DNSNames: []string{hostname},
		},
	}

	// Routing target priority:
	//   1. KEDA interceptor when scale-to-zero is enabled (cold-start handling).
	//   2. TraefikService (weighted) when progressive delivery is enabled —
	//      argo-rollouts-progressive-delivery-plan T1.4 / EC-2: route to
	//      weighted TraefikService so Argo Rollouts can shift traffic between
	//      stable and canary services during canary steps.
	//   3. Direct to Service for legacy / standard apps.
	serviceTarget := traefikRouteService{Name: resName, Port: port}
	if isScaleToZero(app.Autoscaling) {
		serviceTarget = traefikRouteService{Name: InterceptorService, Port: InterceptorPort}
	} else if ri.ProgressiveDelivery {
		// EC-2 fix: Kind=TraefikService routes to the weighted CRD; the
		// TraefikService itself defines port/services internally.
		serviceTarget = traefikRouteService{
			Name: resName,
			Kind: "TraefikService",
		}
	}

	ingress := traefikIngressRoute{
		APIVersion: "traefik.io/v1alpha1",
		Kind:       "IngressRoute",
		Metadata: k8sMetadata{
			Name:      resName,
			Namespace: ns,
			Labels:    labels,
		},
		Spec: traefikIngressRouteSpec{
			EntryPoints: []string{"web", "websecure"},
			Routes: []traefikRoute{
				{
					Match:       fmt.Sprintf("Host(`%s`)", hostname),
					Kind:        "Rule",
					Middlewares: appRouteMiddlewares(ri, app, resName),
					Services:    []traefikRouteService{serviceTarget},
				},
			},
			TLS: &traefikTLS{SecretName: tlsSecretName},
		},
	}

	var docs docSet
	docs.add(cert)
	if mw := buildBodyLimit(ri, app, resName); mw != nil {
		docs.add(mw)
	}
	if mw := buildRouteHeader(ri, app, resName); mw != nil {
		docs.add(mw)
	}
	docs.add(ingress)

	// Custom domains: each gets its own IngressRoute + Certificate (MEET-2026-04-05-033).
	// Resource names are domain-derived (not index-based) to prevent churn on add/remove.
	for _, cd := range app.CustomDomains {
		suffix, cdTLSName := domainResourceNames(cd.Domain)

		// v2 (CF-managed): CF handles TLS at the edge — no cert-manager Certificate needed.
		// Only generate IngressRoute for Traefik routing (CF Tunnel → Traefik → Pod).
		// v1 (non-CF): Generate both Certificate + IngressRoute (cert-manager handles TLS).
		// Edge: loop-edge terminates TLS for the customer's name, which resolves to the
		// edge, so a challenge for it could never reach this cell (#991).
		if !cd.CFManaged && !ri.CustomDomainTLSAtEdge {
			cdCert := certManagerCertificate{
				APIVersion: "cert-manager.io/v1",
				Kind:       "Certificate",
				Metadata: k8sMetadata{
					Name:      cdTLSName,
					Namespace: ns,
					Labels:    labels,
					Annotations: map[string]string{
						"runtime.getloopscale.com/custom-domain": cd.Domain,
					},
				},
				Spec: certManagerCertificateSpec{
					SecretName: cdTLSName,
					IssuerRef: certIssuerRef{
						Name: ri.clusterIssuerName(),
						Kind: "ClusterIssuer",
					},
					DNSNames: []string{cd.Domain},
				},
			}
			docs.add(cdCert)
		}

		// IngressRoute always needed — Traefik must match Host() for routing.
		// Same target priority as primary route: scale-to-zero interceptor >
		// TraefikService (progressive delivery) > direct Service. EC-9 fix:
		// custom domains MUST also point at TraefikService when progressive
		// delivery is enabled, otherwise canary traffic split is bypassed.
		cdServiceTarget := traefikRouteService{Name: resName, Port: port}
		if isScaleToZero(app.Autoscaling) {
			cdServiceTarget = traefikRouteService{Name: InterceptorService, Port: InterceptorPort}
		} else if ri.ProgressiveDelivery {
			cdServiceTarget = traefikRouteService{
				Name: resName,
				Kind: "TraefikService",
			}
		}

		cdIngress := traefikIngressRoute{
			APIVersion: "traefik.io/v1alpha1",
			Kind:       "IngressRoute",
			Metadata: k8sMetadata{
				Name:      suffix,
				Namespace: ns,
				Labels:    labels,
				Annotations: map[string]string{
					"runtime.getloopscale.com/custom-domain": cd.Domain,
				},
			},
			Spec: traefikIngressRouteSpec{
				EntryPoints: []string{"web", "websecure"},
				Routes: []traefikRoute{
					{
						Match:       fmt.Sprintf("Host(`%s`)", cd.Domain),
						Kind:        "Rule",
						Middlewares: appRouteMiddlewares(ri, app, resName),
						Services:    []traefikRouteService{cdServiceTarget},
					},
				},
			},
		}

		// v1: TLS terminates at Traefik using cert-manager secret
		// v2: TLS terminates at CF edge — Traefik sees plain HTTP from tunnel
		// Edge: the origin load balancer sends HTTPS, which Traefik serves with its default
		// certificate; the load balancer does not check it, and no Secret is waited for.
		switch {
		case cd.CFManaged:
		case ri.CustomDomainTLSAtEdge:
			cdIngress.Spec.TLS = &traefikTLS{}
		default:
			cdIngress.Spec.TLS = &traefikTLS{SecretName: cdTLSName}
		}

		docs.add(cdIngress)
	}

	return docs.result()
}

// domainResourceNames returns stable K8s resource names for a custom domain's
// IngressRoute and Certificate. Both names are guaranteed ≤ 63 characters.
// MEET-2026-04-05-033: Domain-derived naming prevents resource churn.
// CODE-005 fix: tls- prefix is accounted for in the length budget.
func domainResourceNames(domain string) (ingressName, certName string) {
	s := strings.ToLower(domain)
	s = strings.ReplaceAll(s, ".", "-")
	base := "cd-" + s

	// Budget: certName = "tls-" + ingressName, so ingressName max = 59 chars
	const maxIngressLen = 59

	if len(base) <= maxIngressLen {
		ingressName = base
	} else {
		// Truncate + append 8-char hash of full domain to prevent collisions
		h := fmt.Sprintf("%x", hashDomain(domain))[:8]
		ingressName = base[:maxIngressLen-9] + "-" + h // 50 + 1 + 8 = 59
	}
	ingressName = strings.TrimRight(ingressName, "-")

	certName = "tls-" + ingressName
	return ingressName, certName
}

// hashDomain returns a deterministic hash of a domain string for collision avoidance.
func hashDomain(domain string) uint64 {
	// FNV-1a 64-bit: fast, deterministic, no crypto needed (not a security hash).
	var h uint64 = 14695981039346656037
	for i := 0; i < len(domain); i++ {
		h ^= uint64(domain[i])
		h *= 1099511628211
	}
	return h
}
