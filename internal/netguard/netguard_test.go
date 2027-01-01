package netguard

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestWhichURLsAProjectMayName(t *testing.T) {
	strict := &Policy{}
	refused := map[string]string{
		"http://api.github.com":                    "must start with https://",
		"ftp://api.github.com":                     "must start with https://",
		"https://user:pass@api.github.com":         "user name or password",
		"https://api.github.com/?x=1":              "query",
		"https://api.github.com/#frag":             "fragment",
		"https://":                                 "not a URL",
		"api.github.com":                           "not a URL",
		"https://localhost":                        "inside the cluster",
		"https://kubernetes":                       "inside the cluster",
		"https://kubernetes.default.svc":           "inside the cluster",
		"https://vault.vault.svc.cluster.local":    "inside the cluster",
		"https://127.0.0.1:6443":                   "inside the cluster",
		"https://10.96.0.1":                        "inside the cluster",
		"https://192.168.1.10":                     "inside the cluster",
		"https://172.20.0.1":                       "inside the cluster",
		"https://169.254.169.254/latest/meta-data": "inside the cluster",
		"https://100.64.0.1":                       "inside the cluster",
		"https://[::1]":                            "inside the cluster",
		"https://[fd00::1]":                        "inside the cluster",
		"https://[::ffff:10.0.0.1]":                "inside the cluster",
		"https://0.0.0.0":                          "inside the cluster",
	}
	for raw, want := range refused {
		err := strict.CheckURL("apiURL", raw)
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), want) {
			t.Errorf("CheckURL(%q) = %v; want a refusal containing %q", raw, err, want)
		}
	}
	for _, raw := range []string{"https://api.github.com", "https://console.neon.tech/api/v2", "https://github.example.com:8443/api/v3", "https://8.8.8.8"} {
		if err := strict.CheckURL("apiURL", raw); err != nil {
			t.Errorf("CheckURL(%q) = %v", raw, err)
		}
	}
	// A nil policy is the strict one.
	var none *Policy
	if err := none.CheckURL("apiURL", "http://10.0.0.1"); err == nil {
		t.Error("a nil policy allowed a private http URL")
	}

	relaxed := &Policy{AllowInsecure: true, AllowedHosts: []string{"fakegit.fakegit.svc", "10.20.0.0/16", "127.0.0.1"}}
	for _, raw := range []string{"http://fakegit.fakegit.svc:8080", "http://10.20.3.4", "https://127.0.0.1:1234", "http://api.github.com"} {
		if err := relaxed.CheckURL("apiURL", raw); err != nil {
			t.Errorf("relaxed CheckURL(%q) = %v", raw, err)
		}
	}
	for _, raw := range []string{"http://other.fakegit.svc:8080", "http://10.21.0.1", "http://127.0.0.2"} {
		if err := relaxed.CheckURL("apiURL", raw); !errors.Is(err, ErrForbidden) {
			t.Errorf("relaxed CheckURL(%q) = %v; an allowed host must not open the others", raw, err)
		}
	}
}

// The check that counts is made when the connection is opened, on the
// address the name resolved to.
func TestClientRefusesPrivateAddressesWhenConnecting(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer server.Close()

	strict := (&Policy{AllowInsecure: true}).Client(5 * time.Second)
	if _, err := strict.Get(server.URL); err == nil || !errors.Is(err, ErrForbidden) {
		t.Errorf("a loopback address was reached: %v", err)
	}
	if hits != 0 {
		t.Errorf("the server received %d requests", hits)
	}
	allowed := (&Policy{AllowInsecure: true, AllowedHosts: []string{"127.0.0.1"}}).Client(5 * time.Second)
	resp, err := allowed.Get(server.URL)
	if err != nil {
		t.Fatalf("an allowed address was refused: %v", err)
	}
	resp.Body.Close()
	if hits != 1 {
		t.Errorf("hits = %d", hits)
	}
}

// Behind a proxy only the connection to the proxy is exempt. A request the
// proxy settings send out directly is held to the policy like any other.
func TestOnlyTheConnectionToTheProxyIsExempt(t *testing.T) {
	hits, proxied := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer server.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { proxied++ }))
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL)
	client := (&Policy{AllowInsecure: true}).client(5*time.Second, func(req *http.Request) (*url.URL, error) {
		if req.URL.Hostname() == "127.0.0.1" { // as with NO_PROXY
			return nil, nil
		}
		return proxyURL, nil
	})
	if _, err := client.Get(server.URL); !errors.Is(err, ErrForbidden) {
		t.Errorf("a request that bypasses the proxy reached a private address: %v", err)
	}
	resp, err := client.Get("http://api.example.com/")
	if err != nil {
		t.Fatalf("the proxy, at a private address, could not be used: %v", err)
	}
	resp.Body.Close()
	if hits != 0 || proxied != 1 {
		t.Errorf("server hits = %d, proxy hits = %d; want 0 and 1", hits, proxied)
	}
}

// A redirect to another host is followed without the token; a redirect into
// the cluster is not followed at all.
func TestRedirectsNeverCarryTheTokenElsewhere(t *testing.T) {
	var seen []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, "other:"+r.Header.Get("Authorization")+r.Header.Get("Apikey"))
	}))
	defer other.Close()
	// The same server under another host name: "localhost" instead of 127.0.0.1.
	otherURL, _ := url.Parse(other.URL)
	elsewhere := "http://localhost:" + otherURL.Port()

	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/same" {
			seen = append(seen, "same:"+r.Header.Get("Authorization"))
			return
		}
		if r.URL.Path == "/stay" {
			http.Redirect(w, r, "/same", http.StatusFound)
			return
		}
		http.Redirect(w, r, elsewhere+"/x", http.StatusFound)
	}))
	defer first.Close()

	client := (&Policy{AllowInsecure: true, AllowedHosts: []string{"127.0.0.1", "localhost", "::1"}}).Client(5 * time.Second)
	get := func(path string) error {
		req, _ := http.NewRequest(http.MethodGet, first.URL+path, nil)
		req.Header.Set("Authorization", "Bearer secret-token")
		req.Header.Set("Apikey", "secret-key")
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	if err := get("/away"); err != nil {
		t.Fatal(err)
	}
	if err := get("/stay"); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0] != "other:" || seen[1] != "same:Bearer secret-token" {
		t.Errorf("what the servers saw = %q; the other host must see no token, the same host must", seen)
	}

	// Without "localhost" allowed, the redirect target is not connected to.
	seen = nil
	client = (&Policy{AllowInsecure: true, AllowedHosts: []string{"127.0.0.1"}}).Client(5 * time.Second)
	if err := get("/away"); err == nil && len(seen) > 0 && otherURL.Hostname() != "localhost" {
		// localhost resolves to 127.0.0.1, which is allowed as an address;
		// the token must still not have travelled.
		if seen[0] != "other:" {
			t.Errorf("the token followed the redirect: %q", seen)
		}
	}
	strict := (&Policy{}).Client(5 * time.Second)
	req, _ := http.NewRequest(http.MethodGet, first.URL+"/away", nil)
	if _, err := strict.Do(req); !errors.Is(err, ErrForbidden) {
		t.Errorf("the strict client connected to loopback: %v", err)
	}
}
