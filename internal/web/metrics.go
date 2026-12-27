package web

import (
	"net/url"
	"sort"

	ginMw "github.com/Laisky/gin-middlewares/v7"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/laisky-blog-graphql/library/clientip"
)

// enableWebMetrics reuses trusted startup site configuration and public origin
// as the allowlist; never derive a label from the inbound Host or raw URL.
func enableWebMetrics(router gin.IRouter, sites siteConfigSet, publicOrigin string) error {
	hosts := make(map[string]struct{}, len(sites.hostIndex)+1)
	for host := range sites.hostIndex {
		if host = clientip.NormalizeHost(host); host != "" {
			hosts[host] = struct{}{}
		}
	}
	// publicOrigin is already validated by LoadPublicOrigin at server startup.
	if parsed, err := url.Parse(publicOrigin); err == nil {
		if host := clientip.NormalizeHost(parsed.Hostname()); host != "" {
			hosts[host] = struct{}{}
		}
	}
	allowed := make([]string, 0, len(hosts))
	for host := range hosts {
		allowed = append(allowed, host)
	}
	sort.Strings(allowed)
	return ginMw.EnableMetric(router, ginMw.WithBoundedRequestLabels(allowed...))
}
