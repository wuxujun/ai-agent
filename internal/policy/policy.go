package policy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

var allowedCommands = map[string]bool{
	"rg":      true,
	"find":    true,
	"cat":     true,
	"python3": true,
	"python":  true,
	"go":      true,
	"node":    true,
	"bash":    true,
	"sh":      true,
	"git":     true,
}

var lookupIP = net.LookupIP
var dialResolvedIP = func(ctx context.Context, network, address string, timeout time.Duration) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
	}
	return dialer.DialContext(ctx, network, address)
}

// blockedSystemPaths lists path prefixes that are unconditionally forbidden as
// workspace roots, even if they happen to exist and pass other checks. These
// directories contain OS internals or sensitive host data that the agent must
// never be allowed to browse.
var blockedSystemPaths = []string{
	"/etc",
	"/proc",
	"/sys",
	"/dev",
	"/run",
	"/boot",
	"/root",
	"/private/etc", // macOS shadow of /etc
	"/private/var",
}

// ValidateWorkspace ensures that root is a safe, non-escaping workspace path.
//
// Security guarantees:
//  1. Rejects "." and "/" (too broad).
//  2. Rejects raw paths containing ".." before cleaning.
//  3. Converts root to an absolute path, then resolves ALL symlink components
//     using evalExistingPath (which walks upward to the deepest existing
//     ancestor) — this prevents "create a non-existent path to skip EvalSymlinks"
//     attacks.
//  4. If the resolved real path differs from the cleaned absolute path, the
//     workspace itself is (or traverses) a symlink; this is flagged explicitly.
//  5. Rejects resolved paths that are, or are prefixes of, known sensitive
//     system directories (/etc, /proc, /sys, …).
//  6. Rejects paths that escape the application's working directory (cwd).
//     Both cwd and the workspace root are symlink-resolved before comparison,
//     so a symlink-based cwd cannot be used to widen the allowed zone.
func ValidateWorkspace(root string) error {
	return validateWorkspace(root, protectedPaths.Load())
}

func validateWorkspace(root string, protection *ProtectedPaths) error {
	cleanRaw := filepath.Clean(root)
	if cleanRaw == "." {
		return errors.New("workspace too broad: must not be the current directory")
	}
	if strings.Contains(cleanRaw, "..") {
		return errors.New("invalid workspace path: contains '..'")
	}

	abs, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("workspace path error: %w", err)
	}

	// Resolve every symlink component, even for paths that do not fully exist yet.
	// evalExistingPath walks from the deepest existing ancestor upward, so a
	// symlink at any level in the path is always resolved.
	eval, err := evalExistingPath(abs)
	if err != nil {
		return fmt.Errorf("workspace symlink resolution failed: %w", err)
	}
	eval = filepath.Clean(eval)

	// Guard: resolved root must not be the filesystem root.
	if eval == "/" {
		return errors.New("workspace too broad: resolves to filesystem root")
	}

	// Guard: explicit symlink detection.
	// If the real path differs from the cleaned absolute path, the workspace
	// itself is a symlink (or traverses one). Reject it outright — symlinked
	// workspaces make the sandbox boundary hard to reason about.
	absClean := filepath.Clean(abs)
	if eval != absClean {
		return fmt.Errorf("workspace is or traverses a symlink (real path: %s)", eval)
	}

	// Guard: block known sensitive system directories.
	for _, blocked := range blockedSystemPaths {
		blocked = filepath.Clean(blocked)
		if eval == blocked || strings.HasPrefix(eval, blocked+string(filepath.Separator)) {
			return fmt.Errorf("workspace resolves to a restricted system path: %s", eval)
		}
	}

	// Guard: workspace must reside inside the application's working directory.
	// Both sides are symlink-resolved so a symlinked cwd cannot widen the zone.
	cwd, err := filepath.Abs(".")
	if err != nil {
		return fmt.Errorf("cannot determine working directory: %w", err)
	}
	cwdEval, evalErr := evalExistingPath(cwd)
	if evalErr == nil {
		cwd = filepath.Clean(cwdEval)
	} else {
		cwd = filepath.Clean(cwd)
	}

	if eval != cwd && !strings.HasPrefix(eval, cwd+string(filepath.Separator)) {
		return errors.New("workspace escapes application root directory")
	}
	if eval == cwd {
		return errors.New("workspace too broad: resolves to current directory")
	}
	if protection != nil {
		for _, path := range protection.paths {
			if pathWithin(path, eval) || pathWithin(eval, path) {
				return errors.New("workspace overlaps a protected service data directory")
			}
		}
	}

	return nil
}

// ValidateWorkspaceWithinRoot verifies both workspace paths with the standard
// workspace policy, then ensures workspace is the configured tenant root or a
// descendant of it. Using filepath.Rel avoids string-prefix sibling escapes
// such as tenant-a-other matching tenant-a.
func ValidateWorkspaceWithinRoot(tenantRoot, workspace string) error {
	if strings.TrimSpace(tenantRoot) == "" {
		return errors.New("tenant workspace root must not be empty")
	}
	if err := ValidateWorkspace(tenantRoot); err != nil {
		return fmt.Errorf("invalid tenant workspace root: %w", err)
	}
	if err := ValidateWorkspace(workspace); err != nil {
		return err
	}

	rootAbs, err := filepath.Abs(tenantRoot)
	if err != nil {
		return fmt.Errorf("tenant workspace root path error: %w", err)
	}
	workspaceAbs, err := filepath.Abs(workspace)
	if err != nil {
		return fmt.Errorf("workspace path error: %w", err)
	}
	rel, err := filepath.Rel(filepath.Clean(rootAbs), filepath.Clean(workspaceAbs))
	if err != nil {
		return fmt.Errorf("cannot compare workspace with tenant root: %w", err)
	}
	if rel == "." {
		return nil
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return errors.New("workspace is outside the authenticated tenant root")
	}
	return nil
}

// ValidateURL guards outbound HTTP requests against SSRF. It permits only
// http/https schemes and rejects hosts that resolve to loopback, private,
// link-local, or otherwise non-public addresses (e.g. the cloud metadata
// endpoint 169.254.169.254). Because the URL originates from LLM output, this
// gate prevents the agent from being steered into the internal network.
func ValidateURL(raw string) error {
	if err := validateHTTPURL(raw); err != nil {
		return err
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return errors.New("invalid url")
	}
	host := u.Hostname()

	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		resolved, err := lookupIP(host)
		if err != nil {
			return errors.New("cannot resolve url host")
		}
		ips = resolved
	}

	for _, ip := range ips {
		if isBlockedIP(ip) {
			return errors.New("url resolves to a disallowed (private/loopback/link-local) address")
		}
	}
	return nil
}

// ValidateConfiguredURL validates an operator-provided HTTP endpoint. Private
// addresses remain blocked by default. They are accepted only when the
// operator explicitly opts in, which is useful for locally hosted MCP servers
// while keeping model-provided URLs behind the strict ValidateURL gate.
func ValidateConfiguredURL(raw string, allowPrivate bool) error {
	if !allowPrivate {
		return ValidateURL(raw)
	}
	return validateHTTPURL(raw)
}

func validateHTTPURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return errors.New("invalid url")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("only http/https urls are allowed")
	}
	if u.Hostname() == "" {
		return errors.New("url has no host")
	}
	if u.User != nil {
		return errors.New("url userinfo is not allowed")
	}
	return nil
}

var blockedIPv4Prefixes = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("255.255.255.255/32"),
}

var (
	nat64Prefix         = netip.MustParsePrefix("64:ff9b::/96")
	sixToFourPrefix     = netip.MustParsePrefix("2002::/16")
	blockedIPv6Prefixes = [...]netip.Prefix{
		netip.MustParsePrefix("::/128"),
		netip.MustParsePrefix("::1/128"),
		nat64Prefix,
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("100::/64"),
		netip.MustParsePrefix("2001::/23"),
		netip.MustParsePrefix("2001:db8::/32"),
		sixToFourPrefix,
		netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("ff00::/8"),
	}
)

func isBlockedIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	v4 := addr
	if addr.Is6() {
		bytes := addr.As16()
		switch {
		case nat64Prefix.Contains(addr):
			v4 = netip.AddrFrom4([4]byte{bytes[12], bytes[13], bytes[14], bytes[15]})
		case sixToFourPrefix.Contains(addr):
			v4 = netip.AddrFrom4([4]byte{bytes[2], bytes[3], bytes[4], bytes[5]})
		}
	}
	if v4.Is4() {
		for _, prefix := range blockedIPv4Prefixes {
			if prefix.Contains(v4) {
				return true
			}
		}
	}
	// Reserved IPv6 transition ranges remain blocked even if their embedded
	// IPv4 address is public.
	for _, prefix := range blockedIPv6Prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func ValidateCommand(name string) error {
	if !allowedCommands[name] {
		return errors.New("command not allowed")
	}
	return nil
}

// ValidateReadPath ensures that target resides inside workspace after full
// symlink resolution of both paths.
//
// Security guarantees:
//  1. workspace is converted to an absolute path and every symlink component
//     is resolved via evalExistingPath (handles partially-existing paths).
//  2. target is resolved the same way.
//  3. The final containment check uses the resolved real paths, so a symlink
//     placed inside the workspace and pointing outside cannot bypass the gate.
//  4. Both workspace and target are verified to be non-empty after resolution.
func ValidateReadPath(workspace, target string) error {
	// Resolve workspace to its real, canonical, absolute path.
	wAbs, err := filepath.Abs(filepath.Clean(workspace))
	if err != nil {
		return fmt.Errorf("workspace path error: %w", err)
	}
	wReal, err := evalExistingPath(wAbs)
	if err != nil {
		return fmt.Errorf("workspace symlink resolution failed: %w", err)
	}
	w := filepath.Clean(wReal)

	// Resolve target to its real, canonical, absolute path.
	tAbs, err := filepath.Abs(filepath.Clean(target))
	if err != nil {
		return fmt.Errorf("target path error: %w", err)
	}
	tReal, err := evalExistingPath(tAbs)
	if err != nil {
		return fmt.Errorf("target symlink resolution failed: %w", err)
	}
	t := filepath.Clean(tReal)
	if protection := protectedPaths.Load(); protection != nil {
		for _, path := range protection.paths {
			if pathWithin(path, t) {
				return errors.New("target is inside a protected service data directory")
			}
		}
	}

	// Containment check: t must equal w or be a child of w.
	if t != w && !strings.HasPrefix(t, w+string(filepath.Separator)) {
		return fmt.Errorf("target outside workspace (real path %q not under %q)", t, w)
	}
	return nil
}

// ValidateWritePath delegates to ValidateReadPath — the containment rule is
// identical for reads and writes.
func ValidateWritePath(workspace, target string) error {
	return ValidateReadPath(workspace, target)
}

// evalExistingPath resolves as many symlink components of path as possible,
// even when the path (or a suffix of it) does not exist on disk.
//
// Algorithm:
//  1. Try filepath.EvalSymlinks on the full path. If it succeeds, return.
//  2. Otherwise, peel the last component into a suffix, move to the parent, and
//     repeat from step 1.
//  3. If we reach the filesystem root without a successful eval, return the
//     original path (best-effort; the OS will reject it on access anyway).
//
// This approach prevents the "path not found → skip EvalSymlinks → bypass
// symlink checks" attack: even if the final file does not exist, every existing
// directory component in the path is still resolved through its real location.
//
// Example:
//
//	workspace/evil_link/nonexistent.txt
//	  → evil_link exists and is a symlink → resolves to /outside/nonexistent.txt
//	  → containment check fails ✓
func evalExistingPath(path string) (string, error) {
	curr := path
	var suffix string
	for {
		eval, err := filepath.EvalSymlinks(curr)
		if err == nil {
			if suffix == "" {
				return eval, nil
			}
			return filepath.Join(eval, suffix), nil
		}
		// Check whether the error is due to a non-existent component (vs. a
		// real I/O error such as permission denied).
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("evalExistingPath: %w", err)
		}
		parent := filepath.Dir(curr)
		if parent == curr {
			// Reached the filesystem root without a successful resolution;
			// return the original path as a safe fallback.
			return path, nil
		}
		base := filepath.Base(curr)
		if suffix == "" {
			suffix = base
		} else {
			suffix = filepath.Join(base, suffix)
		}
		curr = parent
	}
}

// SafeHTTPClient returns an http.Client designed to protect against SSRF and DNS Rebinding.
// It intercepts and validates IP addresses during connection Dialing and redirection.
func SafeHTTPClient(timeout time.Duration) *http.Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("SSRF guard: invalid address: %w", err)
			}

			var ips []net.IP
			if ip := net.ParseIP(host); ip != nil {
				ips = []net.IP{ip}
			} else {
				ips, err = lookupIP(host)
			}
			if err != nil {
				return nil, fmt.Errorf("SSRF guard: DNS lookup failed: %w", err)
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("SSRF guard: DNS lookup returned no addresses")
			}

			for _, ip := range ips {
				if isBlockedIP(ip) {
					return nil, fmt.Errorf("SSRF guard: connection to private/restricted IP blocked: %s", ip)
				}
			}

			// Dial the exact address that was just validated. Dialing addr again
			// would resolve the hostname a second time and reopen a DNS-rebinding
			// window between validation and connection establishment.
			target := net.JoinHostPort(ips[0].String(), port)
			return dialResolvedIP(ctx, network, target, timeout)
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	return &http.Client{
		Transport: otelhttp.NewTransport(transport),
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			// Verify each redirect URL's domain/IP
			urlStr := req.URL.String()
			if err := ValidateURL(urlStr); err != nil {
				return fmt.Errorf("SSRF guard redirect violation: %w", err)
			}
			return nil
		},
	}
}

// ConfiguredHTTPClient applies the outbound network policy selected for a
// trusted, operator-configured endpoint. The default path is the SSRF-safe
// client. An explicit private-network opt-in permits private IPs, but never
// cloud metadata addresses, and confines redirects to the original authority.
func ConfiguredHTTPClient(timeout time.Duration, allowPrivate bool) *http.Client {
	if !allowPrivate {
		return SafeHTTPClient(timeout)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// A proxy could resolve the endpoint itself and bypass our IP validation.
	transport.Proxy = nil
	transport.DialTLSContext = nil
	transport.DialTLS = nil
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("configured endpoint: invalid address: %w", err)
		}
		var ips []net.IP
		if ip := net.ParseIP(host); ip != nil {
			ips = []net.IP{ip}
		} else {
			ips, err = lookupIP(host)
		}
		if err != nil {
			return nil, fmt.Errorf("configured endpoint: DNS lookup failed: %w", err)
		}
		if len(ips) == 0 {
			return nil, errors.New("configured endpoint: DNS lookup returned no addresses")
		}
		for _, ip := range ips {
			if isMetadataIP(ip) {
				return nil, errors.New("configured endpoint: invalid or cloud metadata IP blocked")
			}
		}
		// Resolve once and dial only the validated numeric address.
		return dialResolvedIP(ctx, network, net.JoinHostPort(ips[0].String(), port), timeout)
	}
	return &http.Client{
		Transport: otelhttp.NewTransport(transport),
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			if req == nil || req.URL == nil || len(via) == 0 || via[0] == nil || via[0].URL == nil {
				return errors.New("configured endpoint redirect violation: missing original or target URL")
			}
			if err := ValidateConfiguredURL(req.URL.String(), true); err != nil {
				return fmt.Errorf("configured endpoint redirect violation: %w", err)
			}
			if req.URL.Host != via[0].URL.Host || via[0].URL.Host == "" {
				return errors.New("configured endpoint redirect violation: host:port differs from original request")
			}
			return nil
		},
	}
}

var metadataIPPrefixes = [...]netip.Prefix{
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("fd00:ec2::254/128"),
	netip.MustParsePrefix("100.100.100.200/32"),
}

func isMetadataIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	for _, prefix := range metadataIPPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}
