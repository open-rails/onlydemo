package main

import (
	"bytes"
	_ "embed"
	"html/template"
	"net/http"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
)

type routeInfo struct {
	Method string
	Path   string
}

func (r routeInfo) CanOpen() bool {
	return r.Method == http.MethodGet && !strings.ContainsAny(r.Path, ":{}*")
}

type routeSection struct {
	ID          string
	Name        string
	Description string
	Routes      []routeInfo
}

//go:embed homepage.html
var homepageHTML string

var homepageTemplate = template.Must(template.New("homepage").Parse(homepageHTML))

func homepage(r *gin.Engine) gin.HandlerFunc {
	return func(c *gin.Context) {
		var appRoutes []routeInfo
		var mountedAuthRoutes []routeInfo
		var mountedBillingRoutes []routeInfo
		// Application and library endpoints come from Gin's live route table.
		for _, route := range r.Routes() {
			info := routeInfo{Method: route.Method, Path: route.Path}
			switch {
			case strings.HasPrefix(route.Path, "/auth/"), strings.HasPrefix(route.Path, "/.well-known/"), strings.HasPrefix(route.Path, "/oidc/"):
				mountedAuthRoutes = append(mountedAuthRoutes, info)
			case strings.HasPrefix(route.Path, "/billing/"):
				mountedBillingRoutes = append(mountedBillingRoutes, info)
			default:
				appRoutes = append(appRoutes, info)
			}
		}
		sections := []routeSection{
			{ID: "application", Name: "Application routes", Description: "Routes registered by this demo, including the homepage, channel, post, and inbox API.", Routes: sortedRoutes(appRoutes)},
			{ID: "openrails", Name: "OpenRails routes", Description: "Routes enabled by the billing runtime configuration, including verified provider callbacks.", Routes: sortedRoutes(mountedBillingRoutes)},
			{ID: "auth", Name: "Authentication routes", Description: "Sign-in, registration and account routes enabled by the current configuration. Disabled features are omitted.", Routes: sortedRoutes(mountedAuthRoutes)},
		}
		var body bytes.Buffer
		if err := homepageTemplate.Execute(&body, sections); err != nil {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Data(http.StatusOK, "text/html; charset=utf-8", body.Bytes())
	}
}

func sortedRoutes(routes []routeInfo) []routeInfo {
	result := append([]routeInfo(nil), routes...)
	sort.Slice(result, func(i, j int) bool {
		if result[i].Path != result[j].Path {
			return result[i].Path < result[j].Path
		}
		return result[i].Method < result[j].Method
	})
	return result
}
