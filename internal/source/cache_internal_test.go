package source

import (
	"fmt"
	"strings"
	"testing"
)

// What is remembered between polls is bounded in number of answers and in
// bytes, whatever the Git host sends.
func TestRememberedAnswersAreBounded(t *testing.T) {
	g := NewGitHub(GitHubOptions{BaseURL: "https://example.test", Owner: "o", Repo: "r"})
	big := []byte(strings.Repeat("x", 1<<20))
	for i := range 200 {
		g.remember(fmt.Sprintf("/big/%d", i), cachedResponse{etag: "e", body: big})
		if _, bytes := g.cacheSize(); bytes > maxCachedBytes {
			t.Fatalf("after %d answers of 1 MiB the cache holds %d bytes; the limit is %d", i+1, bytes, maxCachedBytes)
		}
	}
	for i := range 3 * maxCachedURLs {
		g.remember(fmt.Sprintf("/small/%d", i), cachedResponse{etag: "e", body: []byte("x")})
		if entries, _ := g.cacheSize(); entries > maxCachedURLs {
			t.Fatalf("the cache holds %d answers; the limit is %d", entries, maxCachedURLs)
		}
	}
	// Replacing an answer does not count it twice.
	fresh := NewGitHub(GitHubOptions{BaseURL: "https://example.test", Owner: "o", Repo: "r"})
	for range 100 {
		fresh.remember("/same", cachedResponse{etag: "e", body: big})
	}
	if entries, bytes := fresh.cacheSize(); entries != 1 || bytes > 2<<20 {
		t.Errorf("one answer replaced 100 times: %d entries, %d bytes", entries, bytes)
	}
	// An answer too large to be worth keeping is not kept.
	fresh.remember("/huge", cachedResponse{etag: "e", body: make([]byte, maxCachedBytes)})
	if _, bytes := fresh.cacheSize(); bytes > maxCachedBytes {
		t.Errorf("a huge answer was kept: %d bytes", bytes)
	}
}
