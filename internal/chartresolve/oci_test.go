package chartresolve

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/registry"
)

func TestAuthenticatedOCIChartPull(t *testing.T) {
	// A fixed seed keeps the larger chart reproducible and hard to compress.
	payload := make([]byte, 1<<20)
	rand.New(rand.NewSource(23)).Read(payload)
	srv := httptest.NewTLSServer(chartRegistry(t, payload))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")

	// Helm clones the default transport. Trust just this loopback registry
	// for the duration of this non-parallel test, without disabling TLS checks.
	previous := http.DefaultTransport
	defer func() { http.DefaultTransport = previous }()
	transport := srv.Client().Transport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 5 * time.Second
	http.DefaultTransport = transport

	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dir)
	config := filepath.Join(dir, "helm.json")
	auth := base64.StdEncoding.EncodeToString([]byte("reader:fixture"))
	if err := os.WriteFile(config, []byte(fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, host, auth)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HELM_REGISTRY_CONFIG", config)

	ref := "oci://" + host + "/charts/mychart"
	for _, tc := range []struct{ version, want string }{
		{"1.0.0", "1.0.0"},
		{"", "2.0.0"},
		{"1.1.0", "1.1.0"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			res, cleanup, err := Resolve(ref, Options{Version: tc.version})
			t.Cleanup(cleanup)
			if err != nil {
				t.Fatal(err)
			}
			if !res.IsTemp {
				t.Fatal("expected a temporary chart directory")
			}
			c, err := loader.LoadDir(res.LocalPath)
			if err != nil {
				t.Fatal(err)
			}
			if c.Metadata.Name != "mychart" || c.Metadata.Version != tc.want {
				t.Fatalf("got %s %s, want mychart %s", c.Metadata.Name, c.Metadata.Version, tc.want)
			}
			if tc.want == "1.1.0" {
				got, err := os.ReadFile(filepath.Join(res.LocalPath, "payload.bin"))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, payload) {
					t.Error("extracted payload differs from the original")
				}
			}
			cleanup()
			if _, err := os.Stat(filepath.Dir(res.LocalPath)); !os.IsNotExist(err) {
				t.Fatalf("expected temporary directory to be removed, stat error: %v", err)
			}
		})
	}
}

// chartRegistry serves only the read side of OCI distribution needed by
// Helm: tags, manifests by tag or digest, and content-addressed blobs.
func chartRegistry(t *testing.T, payload []byte) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	const root = "/v2/charts/mychart/"
	serve := func(path, media string, data []byte) {
		mux.HandleFunc(root+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", media)
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			w.Header().Set("Docker-Content-Digest", fmt.Sprintf("sha256:%x", sha256.Sum256(data)))
			w.Write(data)
		})
	}
	blob := func(media string, data []byte) string {
		digest := fmt.Sprintf("sha256:%x", sha256.Sum256(data))
		serve("blobs/"+digest, media, data)
		return fmt.Sprintf(`{"mediaType":%q,"digest":%q,"size":%d}`, media, digest, len(data))
	}
	serve("tags/list", "application/json", []byte(`{"name":"charts/mychart","tags":["1.0.0","1.1.0","2.0.0"]}`))
	const media = "application/vnd.oci.image.manifest.v1+json"
	for _, v := range []string{"1.0.0", "1.1.0", "2.0.0"} {
		config := []byte(fmt.Sprintf(`{"apiVersion":"v2","name":"mychart","version":%q}`, v))
		files := map[string]string{"mychart/Chart.yaml": string(config)}
		if v == "1.1.0" {
			files["mychart/payload.bin"] = string(payload)
		}
		path := filepath.Join(t.TempDir(), "mychart.tgz")
		writeChartTgz(t, path, "mychart", files)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		manifest := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":%s,"layers":[%s]}`, media,
			blob(registry.ConfigMediaType, config), blob(registry.ChartLayerMediaType, data)))
		serve("manifests/"+v, media, manifest)
		serve(fmt.Sprintf("manifests/sha256:%x", sha256.Sum256(manifest)), media, manifest)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "reader" || p != "fixture" {
			w.Header().Set("WWW-Authenticate", `Basic realm="charts"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}
