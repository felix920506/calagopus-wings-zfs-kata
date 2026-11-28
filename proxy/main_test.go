package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

const testPrefix = "/var/lib/calagopus-wings/volumes/"

// create sends a container-create body through rewriteCreate and returns the
// HostConfig that would reach Docker.
func create(t *testing.T, body string) map[string]any {
	t.Helper()
	resolvDir = t.TempDir()
	r := httptest.NewRequest("POST", "/v1.47/containers/create?name=test", strings.NewReader(body))
	if err := rewriteCreate(r, testPrefix, "kata"); err != nil {
		t.Fatalf("rewriteCreate: %v", err)
	}
	out, _ := io.ReadAll(r.Body)
	if r.ContentLength != int64(len(out)) {
		t.Fatalf("ContentLength %d does not match body length %d", r.ContentLength, len(out))
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	dec.UseNumber()
	var spec map[string]any
	if err := dec.Decode(&spec); err != nil {
		t.Fatalf("rewritten body is not JSON: %v", err)
	}
	hc, _ := spec["HostConfig"].(map[string]any)
	return hc
}

func mountTargets(hc map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	mounts, _ := hc["Mounts"].([]any)
	for _, m := range mounts {
		mm := m.(map[string]any)
		out[mm["Target"].(string)] = mm
	}
	return out
}

func TestCreatePathMatches(t *testing.T) {
	for _, p := range []string{"/containers/create", "/v1.47/containers/create"} {
		if !createPath.MatchString(p) {
			t.Errorf("%s should match", p)
		}
	}
	for _, p := range []string{"/containers/json", "/v1.47/containers/abc/start", "/containers/create/x"} {
		if createPath.MatchString(p) {
			t.Errorf("%s should not match", p)
		}
	}
}

func TestPlainContainerUnchanged(t *testing.T) {
	hc := create(t, `{"Image":"busybox","HostConfig":{"NetworkMode":"host"}}`)
	if _, ok := hc["Runtime"]; ok {
		t.Fatalf("runtime set on a container without a server volume: %v", hc["Runtime"])
	}
}

func TestOtherWingsDirectoryUnchanged(t *testing.T) {
	hc := create(t, `{"HostConfig":{"Binds":["/var/lib/calagopus-wings/tmp:/x"]}}`)
	if _, ok := hc["Runtime"]; ok {
		t.Fatal("only mounts under the volumes directory should be sandboxed")
	}
}

func TestServerMountGetsKata(t *testing.T) {
	hc := create(t, `{"HostConfig":{"Mounts":[{"Type":"bind","Source":"`+testPrefix+`abc","Target":"/home/container"}]}}`)
	if hc["Runtime"] != "kata" {
		t.Fatalf("Runtime = %v, want kata", hc["Runtime"])
	}
}

func TestInstallerBindGetsKata(t *testing.T) {
	hc := create(t, `{"HostConfig":{"Binds":["`+testPrefix+`abc:/mnt/server"]}}`)
	if hc["Runtime"] != "kata" {
		t.Fatalf("Runtime = %v, want kata", hc["Runtime"])
	}
}

func TestExplicitRuntimeKept(t *testing.T) {
	hc := create(t, `{"HostConfig":{"Runtime":"runc","Binds":["`+testPrefix+`abc:/home/container"]}}`)
	if hc["Runtime"] != "runc" {
		t.Fatalf("explicit runtime overridden: %v", hc["Runtime"])
	}
	if _, ok := mountTargets(hc)["/etc/resolv.conf"]; ok {
		t.Fatal("Kata workarounds applied to a container that is not going to Kata")
	}
}

func TestDMIMountDropped(t *testing.T) {
	hc := create(t, `{"HostConfig":{"Mounts":[
		{"Type":"bind","Source":"`+testPrefix+`abc","Target":"/home/container"},
		{"Type":"bind","Source":"/x/machine-id","Target":"/etc/machine-id","ReadOnly":true},
		{"Type":"bind","Source":"/x/machine-uuid","Target":"/sys/class/dmi/id/product_uuid","ReadOnly":true}]}}`)
	targets := mountTargets(hc)
	if _, ok := targets["/sys/class/dmi/id/product_uuid"]; ok {
		t.Fatal("product_uuid mount should be dropped for Kata")
	}
	for _, want := range []string{"/home/container", "/etc/machine-id"} {
		if _, ok := targets[want]; !ok {
			t.Fatalf("mount %s should be kept", want)
		}
	}
}

func TestResolvConfFromRequestedDNS(t *testing.T) {
	hc := create(t, `{"HostConfig":{"Dns":["1.1.1.1","1.0.0.1"],"DnsOptions":["ndots:0","timeout:2"],
		"Binds":["`+testPrefix+`abc:/home/container"]}}`)
	m, ok := mountTargets(hc)["/etc/resolv.conf"]
	if !ok {
		t.Fatal("no /etc/resolv.conf mount added")
	}
	if m["ReadOnly"] != true || m["Type"] != "bind" {
		t.Fatalf("resolv.conf mount should be a read-only bind: %v", m)
	}
	data, err := os.ReadFile(m["Source"].(string))
	if err != nil {
		t.Fatal(err)
	}
	want := "nameserver 1.1.1.1\nnameserver 1.0.0.1\noptions ndots:0 timeout:2\n"
	if !strings.HasSuffix(string(data), want) {
		t.Fatalf("resolv.conf = %q, want suffix %q", data, want)
	}
}

func TestCallerResolvConfRespected(t *testing.T) {
	hc := create(t, `{"HostConfig":{"Mounts":[
		{"Type":"bind","Source":"`+testPrefix+`abc","Target":"/home/container"},
		{"Type":"bind","Source":"/mine/resolv.conf","Target":"/etc/resolv.conf"}]}}`)
	if got := mountTargets(hc)["/etc/resolv.conf"]["Source"]; got != "/mine/resolv.conf" {
		t.Fatalf("caller's resolv.conf replaced by %v", got)
	}
}

func TestLargeNumbersPreserved(t *testing.T) {
	hc := create(t, `{"HostConfig":{"Memory":9007199254740993,"Binds":["`+testPrefix+`abc:/home/container"]}}`)
	if got := hc["Memory"].(json.Number).String(); got != "9007199254740993" {
		t.Fatalf("Memory changed to %s (float rounding)", got)
	}
}

func TestInvalidJSONPassedThrough(t *testing.T) {
	resolvDir = t.TempDir()
	body := `{not json`
	r := httptest.NewRequest("POST", "/containers/create", strings.NewReader(body))
	if err := rewriteCreate(r, testPrefix, "kata"); err == nil {
		t.Fatal("expected an error for invalid JSON")
	}
	out, _ := io.ReadAll(r.Body)
	if string(out) != body {
		t.Fatalf("body changed: %q", out)
	}
}
