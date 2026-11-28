// calagopus-docker-proxy: a Docker API proxy for Calagopus Wings.
//
// Wings talks to this socket instead of /var/run/docker.sock. Every request is
// passed through unchanged, except POST /containers/create: if the new
// container bind-mounts anything under the Wings volumes directory (game
// servers and their installers), and no runtime was requested explicitly, the
// proxy sets HostConfig.Runtime to the sandbox runtime (Kata). Wings itself and
// its helper containers (firewall, bandwidth, tundra) stay on Docker's default.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var createPath = regexp.MustCompile(`^(/v[0-9.]+)?/containers/create$`)

func main() {
	listen := flag.String("listen", "/run/calagopus-docker-proxy/docker.sock", "unix socket to listen on")
	upstream := flag.String("upstream", "/var/run/docker.sock", "real Docker socket")
	prefix := flag.String("volumes", "/var/lib/calagopus-wings/volumes/", "mount sources under this prefix get the sandbox runtime")
	runtime := flag.String("runtime", "kata", "runtime for server and installer containers")
	flag.StringVar(&resolvDir, "resolv-dir", "/run/calagopus-docker-proxy/resolv", "where generated resolv.conf files for sandboxed containers are written")
	flag.Parse()
	if err := os.MkdirAll(resolvDir, 0o755); err != nil {
		log.Fatal(err)
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", *upstream)
		},
		DisableCompression: true,
	}
	target, _ := url.Parse("http://docker")
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = transport
	proxy.FlushInterval = -1 // stream logs, events, stats immediately
	proxy.ErrorLog = log.New(os.Stderr, "proxy: ", 0)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && createPath.MatchString(r.URL.Path) {
			if err := rewriteCreate(r, *prefix, *runtime); err != nil {
				log.Printf("create %s: leaving request unchanged: %v", r.URL.Query().Get("name"), err)
			}
		}
		proxy.ServeHTTP(w, r)
	})

	os.Remove(*listen)
	ln, err := net.Listen("unix", *listen)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.Chmod(*listen, 0o660); err != nil {
		log.Fatal(err)
	}
	log.Printf("listening on %s -> %s (volumes %s => runtime %q)", *listen, *upstream, *prefix, *runtime)
	log.Fatal((&http.Server{Handler: handler}).Serve(ln))
}

func rewriteCreate(r *http.Request, prefix, runtime string) error {
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	// Always restore a readable body, even if we bail out below.
	setBody := func(b []byte) {
		r.Body = io.NopCloser(bytes.NewReader(b))
		r.ContentLength = int64(len(b))
		r.Header.Set("Content-Length", strconv.Itoa(len(b)))
		r.TransferEncoding = nil
	}
	if err != nil {
		setBody(body)
		return err
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber() // keep memory/cpu limits exact
	var spec map[string]any
	if err := dec.Decode(&spec); err != nil {
		setBody(body)
		return err
	}
	hc, _ := spec["HostConfig"].(map[string]any)
	name := r.URL.Query().Get("name")
	if hc == nil || !mountsUnder(hc, prefix) {
		setBody(body)
		log.Printf("create %q: default runtime (no server volume mount)", name)
		return nil
	}
	if rt, _ := hc["Runtime"].(string); rt != "" {
		setBody(body)
		log.Printf("create %q: runtime %q requested explicitly, kept", name, rt)
		return nil
	}
	hc["Runtime"] = runtime
	dropped := dropGuestIncompatibleMounts(hc)
	resolv, err := addResolvConf(hc)
	if err != nil {
		// Without it the sandboxed container has no working DNS; fail loudly in the log.
		log.Printf("create %q: could not set up resolv.conf: %v", name, err)
	}
	out, err := json.Marshal(spec)
	if err != nil {
		setBody(body)
		return err
	}
	setBody(out)
	log.Printf("create %q: server volume mount -> runtime %q", name, runtime)
	for _, t := range dropped {
		log.Printf("create %q: dropped mount %s (not available in the Kata guest)", name, t)
	}
	if resolv != "" {
		log.Printf("create %q: /etc/resolv.conf -> %s", name, resolv)
	}
	return nil
}

var resolvDir string

// On user-defined networks Docker points containers at its embedded resolver
// 127.0.0.11, which only works inside a host network namespace. In a Kata VM
// that address is the guest's own loopback and every lookup times out. Give the
// container a resolv.conf that queries the requested upstream servers directly.
func addResolvConf(hc map[string]any) (string, error) {
	mounts, _ := hc["Mounts"].([]any)
	for _, m := range mounts {
		if mm, ok := m.(map[string]any); ok && mm["Target"] == "/etc/resolv.conf" {
			return "", nil // caller supplied its own
		}
	}
	servers := stringList(hc["Dns"])
	if len(servers) == 0 {
		servers = hostNameservers()
	}
	if len(servers) == 0 {
		servers = []string{"1.1.1.1", "1.0.0.1"}
	}
	var b strings.Builder
	b.WriteString("# generated by calagopus-docker-proxy (Kata guests cannot reach Docker's 127.0.0.11)\n")
	for _, ns := range servers {
		b.WriteString("nameserver " + ns + "\n")
	}
	if search := stringList(hc["DnsSearch"]); len(search) > 0 {
		b.WriteString("search " + strings.Join(search, " ") + "\n")
	}
	if opts := stringList(hc["DnsOptions"]); len(opts) > 0 {
		b.WriteString("options " + strings.Join(opts, " ") + "\n")
	}
	content := []byte(b.String())
	sum := sha256.Sum256(content)
	path := filepath.Join(resolvDir, hex.EncodeToString(sum[:8])+".conf")
	if _, err := os.Stat(path); err != nil {
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, content, 0o644); err != nil {
			return "", err
		}
		if err := os.Rename(tmp, path); err != nil {
			return "", err
		}
	}
	hc["Mounts"] = append(mounts, map[string]any{
		"Type": "bind", "Source": path, "Target": "/etc/resolv.conf", "ReadOnly": true,
	})
	return path, nil
}

func stringList(v any) []string {
	var out []string
	if list, ok := v.([]any); ok {
		for _, x := range list {
			if s, ok := x.(string); ok && s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// Upstream servers of systemd-resolved (its 127.0.0.53 stub is unreachable from a VM too).
func hostNameservers() []string {
	data, err := os.ReadFile("/run/systemd/resolve/resolv.conf")
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "nameserver" && !strings.HasPrefix(f[1], "127.") {
			out = append(out, f[1])
		}
	}
	return out
}

// The Kata guest kernel has no DMI sysfs, so /sys/class/dmi/id/* does not exist
// in the VM and the agent cannot create a mount point on the read-only /sys:
// container creation fails with "Read-only file system". Wings bind-mounts a
// per-server /sys/class/dmi/id/product_uuid (system.machine_id); inside a VM the
// host's UUID is not visible anyway, so dropping that mount loses nothing.
var guestIncompatibleTargets = []string{"/sys/class/dmi/"}

func dropGuestIncompatibleMounts(hc map[string]any) []string {
	mounts, ok := hc["Mounts"].([]any)
	if !ok {
		return nil
	}
	var kept []any
	var dropped []string
	for _, m := range mounts {
		if mm, ok := m.(map[string]any); ok {
			target, _ := mm["Target"].(string)
			if hasAnyPrefix(target, guestIncompatibleTargets) {
				dropped = append(dropped, target)
				continue
			}
		}
		kept = append(kept, m)
	}
	if kept == nil {
		kept = []any{}
	}
	hc["Mounts"] = kept
	return dropped
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func mountsUnder(hc map[string]any, prefix string) bool {
	if mounts, ok := hc["Mounts"].([]any); ok {
		for _, m := range mounts {
			if mm, ok := m.(map[string]any); ok {
				if src, _ := mm["Source"].(string); strings.HasPrefix(src, prefix) {
					return true
				}
			}
		}
	}
	if binds, ok := hc["Binds"].([]any); ok {
		for _, b := range binds {
			if s, ok := b.(string); ok && strings.HasPrefix(strings.SplitN(s, ":", 2)[0], prefix) {
				return true
			}
		}
	}
	return false
}
