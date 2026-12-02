package dashboard

import (
	"embed"
	"io/fs"
	"net"
	"net/http"
	"strings"

	"github.com/filswan/go-mcs-sdk/mcs/api/common/logs"
	"github.com/gin-gonic/gin"
)

//go:embed ui/dist/*
var staticFiles embed.FS

// Server serves the dashboard UI
type Server struct {
	router    *gin.Engine
	host      string
	port      string
	apiTarget string
	// openAPI is set when the dashboard binds a network address; see
	// openAPIGuard. On loopback every client is local, as the API is.
	openAPI *openAPIGuard
}

// NewServer creates a new dashboard server
func NewServer(host string, port string, apiTarget string) *Server {
	s := &Server{
		host:      host,
		port:      port,
		apiTarget: apiTarget,
	}
	if !isLoopbackHost(host) {
		s.openAPI = newOpenAPIGuard(apiTarget)
	}
	return s
}

// Start starts the dashboard server
func (s *Server) Start() error {
	gin.SetMode(gin.ReleaseMode)
	s.router = gin.New()
	s.router.UseRawPath = true
	s.router.UnescapePathValues = true
	s.router.Use(gin.Recovery())
	// The dashboard forwards the operator's token to the API, so a
	// DNS-rebinding page reaching it would act with that token.
	s.router.Use(AllowedHosts(s.host), SameOriginWrites(s.host))

	// Serve static files from embedded filesystem
	staticFS, err := fs.Sub(staticFiles, "ui/dist")
	if err != nil {
		return err
	}

	// Serve static assets
	s.router.GET("/assets/*filepath", func(c *gin.Context) {
		c.FileFromFS(c.Request.URL.Path, http.FS(staticFS))
	})
	s.router.GET("/favicon.ico", func(c *gin.Context) {
		c.FileFromFS("/favicon.ico", http.FS(staticFS))
	})

	// Proxy API requests to the main server
	s.router.Any("/api/*path", s.proxyAPI)

	// Serve index.html for all other routes (SPA support)
	s.router.NoRoute(func(c *gin.Context) {
		// Don't serve index.html for API routes
		if strings.HasPrefix(c.Request.URL.Path, "/api") {
			c.JSON(404, gin.H{"error": "not found"})
			return
		}
		c.FileFromFS("/", http.FS(staticFS))
	})

	address := net.JoinHostPort(s.host, s.port)
	logs.GetLogger().Infof("Dashboard server starting on %s", address)
	return s.router.Run(address)
}

// proxyAPI proxies requests to the main API server
func (s *Server) proxyAPI(c *gin.Context) {
	// An API without a token is meant for this machine only; proxying it to
	// a client on the network would hand that client operator control.
	if s.openAPI != nil && !loopbackClient(c.Request.RemoteAddr) && s.openAPI.apiOpen() {
		c.JSON(http.StatusForbidden, gin.H{"error": "the API is running without a token (--no-auth), so the dashboard serves it to this machine only; restart the daemon without --no-auth to use the dashboard from the network"})
		return
	}
	// Create proxy request
	// EscapedPath preserves encoded slashes in model IDs. Rebuilding the target
	// from URL.Path would turn openai%2Fgpt-5.4 back into two route segments.
	targetURL := s.apiTarget + c.Request.URL.EscapedPath()
	if c.Request.URL.RawQuery != "" {
		targetURL += "?" + c.Request.URL.RawQuery
	}

	req, err := http.NewRequest(c.Request.Method, targetURL, c.Request.Body)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed to create proxy request"})
		return
	}

	// Copy headers
	for key, values := range c.Request.Header {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}

	// Execute request
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		c.JSON(502, gin.H{"error": "failed to reach API server"})
		return
	}
	defer resp.Body.Close()

	// Copy response headers
	for key, values := range resp.Header {
		for _, value := range values {
			c.Header(key, value)
		}
	}

	c.Status(resp.StatusCode)
	buf := make([]byte, 1024)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			c.Writer.Write(buf[:n])
		}
		if err != nil {
			break
		}
	}
}
