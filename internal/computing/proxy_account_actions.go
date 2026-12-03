package computing

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// maxAuthFileBytes bounds what is read back from a proxy as a login's auth
// file. Real ones are a few kilobytes.
const maxAuthFileBytes = 1 << 20

// ErrProxyAccountNotFound is returned when the named login is not one the
// proxy lists, or the proxy is not one this node's models use.
var ErrProxyAccountNotFound = errors.New("no such login on that proxy")

// proxyEndpointInUse reports whether ep is an endpoint or local endpoint of a
// configured model. Account actions are limited to those, the same proxies
// the Proxies view shows, so the API cannot be pointed at an arbitrary port.
func (s *InferenceService) proxyEndpointInUse(ep string) bool {
	ep = strings.TrimRight(ep, "/")
	if ep == "" {
		return false
	}
	for _, m := range s.mappings() {
		if strings.TrimRight(m.Endpoint, "/") == ep || strings.TrimRight(m.LocalEndpoint, "/") == ep {
			return true
		}
	}
	return false
}

// validAuthFileName accepts a bare auth file name as CLIProxyAPI lists it.
func validAuthFileName(name string) bool {
	return name != "" && len(name) <= 255 && !strings.ContainsAny(name, "/\\\x00") &&
		name != "." && name != ".." && strings.HasSuffix(strings.ToLower(name), ".json")
}

// proxyLogin checks that the proxy at ep lists a login stored as file, and
// returns the proxy endpoint normalised.
func (s *InferenceService) proxyLogin(ctx context.Context, ep, file string) (string, error) {
	b := s.usageSampler
	if b == nil || b.managementKey == "" {
		return "", fmt.Errorf("set [Inference] CLIProxyManagementKey to manage proxy accounts")
	}
	ep = strings.TrimRight(ep, "/")
	if !validAuthFileName(file) || !s.proxyEndpointInUse(ep) {
		return "", ErrProxyAccountNotFound
	}
	if !onThisMachine(ep) {
		return "", fmt.Errorf("not on this machine — the CLIProxyAPI management key is only sent to a proxy on loopback")
	}
	var files authFilesResponse
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := b.management(cctx, ep+"/v0/management/auth-files", &files); err != nil {
		return "", err
	}
	for _, f := range files.Files {
		if f.Name == file {
			return ep, nil
		}
	}
	return "", ErrProxyAccountNotFound
}

// SetProxyAccountDisabled disables or re-enables one login on a CLIProxyAPI
// instance. The auth file stays; the proxy just stops using it.
func (s *InferenceService) SetProxyAccountDisabled(ctx context.Context, endpoint, file string, disabled bool) error {
	ep, err := s.proxyLogin(ctx, endpoint, file)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return s.usageSampler.managementRequest(cctx, http.MethodPatch, ep+"/v0/management/auth-files/status",
		map[string]any{"name": file, "disabled": disabled}, nil)
}

// RemoveProxyAccount removes one login from a CLIProxyAPI instance. The auth
// file is first copied into $CP_PATH/proxy-removed, and nothing is removed if
// that copy cannot be made: a removed sign-in otherwise means signing in again,
// which for some accounts needs a person and a browser. It returns the path of
// the copy.
func (s *InferenceService) RemoveProxyAccount(ctx context.Context, endpoint, file string) (string, error) {
	ep, err := s.proxyLogin(ctx, endpoint, file)
	if err != nil {
		return "", err
	}
	b := s.usageSampler
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var raw []byte
	if err := b.managementRequest(cctx, http.MethodGet,
		ep+"/v0/management/auth-files/download?name="+url.QueryEscape(file), nil, &raw); err != nil {
		return "", fmt.Errorf("could not back up the login before removing it: %w", err)
	}
	if len(raw) == 0 {
		return "", fmt.Errorf("could not back up the login before removing it: the proxy returned an empty file")
	}
	backup, err := s.saveRemovedLogin(ep, file, raw)
	if err != nil {
		return "", fmt.Errorf("could not back up the login before removing it: %w", err)
	}
	if err := b.managementRequest(cctx, http.MethodDelete,
		ep+"/v0/management/auth-files?name="+url.QueryEscape(file), nil, nil); err != nil {
		return backup, err
	}
	return backup, nil
}

// saveRemovedLogin writes a removed login's auth file under
// $CP_PATH/proxy-removed/<host_port>/, owner-readable only: it holds the
// account's tokens.
func (s *InferenceService) saveRemovedLogin(ep, file string, raw []byte) (string, error) {
	u, err := url.Parse(ep)
	if err != nil {
		return "", err
	}
	host := strings.NewReplacer(":", "_", "[", "", "]", "").Replace(u.Host)
	dir := filepath.Join(s.cpPath, "proxy-removed", host)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, time.Now().UTC().Format("20060102T150405Z")+"-"+file)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}
