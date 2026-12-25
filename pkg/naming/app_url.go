package naming

import (
	"fmt"
)

// AppSubdomain is the DNS label of a deployed app's hostname under the apps domain:
// "{tenant}-{project}-{app}-{env}" cut to what fits, then "-" and
// IdentityHash(tenant, project, app, env). It is at most 63 characters and never
// ends with a hyphen.
//
// The hash is what tells two apps apart. Joined and cut alone, (shop, api-v2) and
// (shop-api, v2) shared a hostname (getloopscale/loop-runtime#1387), and so did two
// app names that differ only past the 63rd character (#796).
func AppSubdomain(tenantID, projectID, appName, envName string) string {
	return IdentityName("", tenantID+"-"+projectID+"-"+appName+"-"+envName, MaxKubernetesNameLength, tenantID, projectID, appName, envName)
}

// AppHostname returns the hostname of a deployed app: "{AppSubdomain}.{baseDomain}".
// The IngressRoute renderer, the status and release paths and the app operator all
// derive the host from here, so status.url names the host Traefik routes (J-25).
func AppHostname(tenantID, projectID, appName, envName, baseDomain string) string {
	return AppSubdomain(tenantID, projectID, appName, envName) + "." + baseDomain
}

// AppURL composes the full public URL exposed to users for a permanent
// environment app. Mirror of PreviewURL in preview.go.
//
// Shape: "https://{AppHostname(... publicDomain)}". Returns the empty string
// when publicDomain is empty so callers can detect "no public URL configured"
// without parsing the result (canonical pattern matching PreviewURL).
//
// publicDomain is the operator-configured wildcard root (e.g.
// `prod-dev.getloopscale.app` for the dev-public env). Callers in StatusHandler
// resolve it from PublicDomain with fallback to BaseDomain — that resolution
// stays at the call site because it is a service-wiring concern, not a
// naming concern (mirrors PreviewURL's `PreviewPublicDomain` resolution at
// PreviewService).
func AppURL(tenantID, projectID, appName, envName, publicDomain string) string {
	if publicDomain == "" {
		return ""
	}
	return fmt.Sprintf("https://%s", AppHostname(tenantID, projectID, appName, envName, publicDomain))
}
