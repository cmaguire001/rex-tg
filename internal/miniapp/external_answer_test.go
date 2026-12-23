package miniapp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExternalAnswerRedirectRequiresOwnerTailscaleLogin(t *testing.T) {
	pages := map[string]Page{
		"whole":     {Kind: KindAnswer, Title: "Whole answer", Text: "Saved answer"},
		"bookmarks": {Kind: KindBookmarks},
	}
	s := New(fakeToken, func() int64 { return 42 }, func(id string) (Page, bool) { p, ok := pages[id]; return p, ok }, nil).
		WithTailnetOnly(true).
		WithLogins(&fakeLogins{allow: map[string]bool{"me@example.com": true}})
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	request, err := http.NewRequest(http.MethodGet, server.URL+"/external/answer?id=whole", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Tailscale-User-Login", "me@example.com")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusSeeOther || response.Header.Get("Location") != "/app?p=whole&from=external-answer" {
		t.Fatalf("owner redirect: status=%d location=%q", response.StatusCode, response.Header.Get("Location"))
	}

	for _, tc := range []struct {
		name    string
		path    string
		headers map[string]string
		want    int
	}{
		{"outside tailnet", "/external/answer?id=whole", nil, http.StatusForbidden},
		{"Funnel request", "/external/answer?id=whole", map[string]string{"Tailscale-User-Login": "me@example.com", "Tailscale-Funnel-Request": "1"}, http.StatusForbidden},
		{"unverified owner login", "/external/answer?id=whole", map[string]string{"Tailscale-User-Login": "other@example.com"}, http.StatusNotFound},
		{"wrong page kind", "/external/answer?id=bookmarks", map[string]string{"Tailscale-User-Login": "me@example.com"}, http.StatusNotFound},
		{"unknown page", "/external/answer?id=missing", map[string]string{"Tailscale-User-Login": "me@example.com"}, http.StatusNotFound},
	} {
		req, _ := http.NewRequest(http.MethodGet, server.URL+tc.path, nil)
		for k, v := range tc.headers {
			req.Header.Set(k, v)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != tc.want {
			t.Errorf("%s: status=%d, want %d", tc.name, res.StatusCode, tc.want)
		}
	}

	disabled := New(fakeToken, func() int64 { return 42 }, func(id string) (Page, bool) { p, ok := pages[id]; return p, ok }, nil).
		WithLogins(&fakeLogins{allow: map[string]bool{"me@example.com": true}})
	disabledServer := httptest.NewServer(disabled.Handler())
	defer disabledServer.Close()
	disabledRequest, _ := http.NewRequest(http.MethodGet, disabledServer.URL+"/external/answer?id=whole", nil)
	disabledRequest.Header.Set("Tailscale-User-Login", "me@example.com")
	disabledResponse, err := client.Do(disabledRequest)
	if err != nil {
		t.Fatal(err)
	}
	disabledResponse.Body.Close()
	if disabledResponse.StatusCode != http.StatusNotFound {
		t.Errorf("external answer without tailnet_only: status=%d, want 404", disabledResponse.StatusCode)
	}
}

func TestExternalAnswerAPIIsReadOnlyAndPageScoped(t *testing.T) {
	pages := map[string]Page{
		"whole":     {Kind: KindAnswer, Title: "Whole answer", Text: "Saved answer"},
		"bookmarks": {Kind: KindBookmarks},
	}
	s := New(fakeToken, func() int64 { return 42 }, func(id string) (Page, bool) { p, ok := pages[id]; return p, ok }, nil).
		WithTailnetOnly(true).
		WithLogins(&fakeLogins{allow: map[string]bool{"me@example.com": true}})
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	c := caller{t: t, url: server.URL}
	externalOwner := map[string]string{
		"Tailscale-User-Login": "me@example.com",
		externalAnswerHeader:   "1",
	}
	if code, page := c.do("GET", "/api/page?id=whole", externalOwner, ""); code != http.StatusOK || page["kind"] != KindAnswer || page["can_open_external_answer"] != true || !strings.Contains(page["html"].(string), "Saved answer") {
		t.Fatalf("external Whole answer: %d %v", code, page)
	}

	for _, tc := range []struct {
		name    string
		path    string
		headers map[string]string
	}{
		{"wrong page kind", "/api/page?id=bookmarks", externalOwner},
		{"file browser is outside external scope", "/api/files?id=whole&path=secret.txt", externalOwner},
		{"Annotate API is outside external scope", "/api/annotate?id=whole", externalOwner},
		{"wrong Tailscale login", "/api/page?id=whole", map[string]string{"Tailscale-User-Login": "other@example.com", externalAnswerHeader: "1"}},
		{"marker mixed with key", "/api/page?id=whole", map[string]string{"Tailscale-User-Login": "me@example.com", externalAnswerHeader: "1", "X-Rex-Key": testKey}},
		{"marker mixed with Telegram data", "/api/page?id=whole", map[string]string{"Tailscale-User-Login": "me@example.com", externalAnswerHeader: "1", "X-Telegram-Init-Data": "signed-data"}},
		{"two external markers", "/api/page?id=whole", map[string]string{"Tailscale-User-Login": "me@example.com", externalAnswerHeader: "1", externalBookmarksHeader: "1"}},
	} {
		if code, _ := c.do("GET", tc.path, tc.headers, ""); code != http.StatusForbidden {
			t.Errorf("%s: status=%d, want %d", tc.name, code, http.StatusForbidden)
		}
	}
	if code, _ := c.do("POST", "/api/annotate/bookmark?id=whole", externalOwner, `{"answer":1}`); code != http.StatusForbidden {
		t.Errorf("external Whole answer can save a bookmark: %d", code)
	}
}

func TestExternalAnswerUIUsesTailscaleWithoutMiniAppCredentials(t *testing.T) {
	js := string(appJS)
	for _, want := range []string{
		`var externalAnswerMode = params.get("from") === "external-answer";`,
		`var externalMode = externalBookmarksMode || externalAnswerMode || externalAnnotateMode;`,
		`var initData = externalMode || localBrowserMode ? "" : (tg ? tg.initData : "");`,
		`var key = externalMode || localBrowserMode ? "" : (params.get("k") || "");`,
		`{ "X-Rex-External-Answer": "1" }`,
		`new URL("/external/answer?id=" + encodeURIComponent(id), window.location.href).href`,
		`canOpenExternalAnswer = p.can_open_external_answer === true;`,
		`button("Open in browser", "btn small")`,
		`if (externalAnswerMode) { return; }`,
		`if (!externalAnswerMode) { save(storeKey + ".sent", null); }`,
		`bar.hidden = externalAnswerMode;`,
		`var initialBookmark = params.get("bookmark");`,
		`function backToList() {`,
		`v.showItem(backToList);`,
		`back.addEventListener("click", backToList);`,
		`url.searchParams.set("bookmark", String(bookmarkID));`,
		`window.history.replaceState(window.history.state, "", url.pathname + url.search + url.hash);`,
		`if (!externalAnswerMode) {`,
		`markBlocks(page, one);`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js lacks external answer or bookmark URL behavior %q", want)
		}
	}
	if !strings.Contains(string(appHTML), `.abar[hidden] { display: none; }`) {
		t.Fatal("external Whole answer must hide its annotation bar")
	}
}

// External pages require a paired owner, not just a trusted Tailscale
// login: after `rex-tg unpair` a learned or configured login must stop
// reading at once, even before the daemon restarts.
func TestExternalPagesRequirePairedOwner(t *testing.T) {
	owner := int64(42)
	pages := map[string]Page{
		"whole": {Kind: KindAnswer, Title: "Whole answer", Text: "Saved answer", Dir: "/tmp"},
	}
	s := New(fakeToken, func() int64 { return owner }, func(id string) (Page, bool) { p, ok := pages[id]; return p, ok }, nil).
		WithBookmarks(&fakeBookmarks{}).
		WithLaunch(&fakeLauncher{}, func(string) bool { return false }).
		WithAnnotate(&fakeAnnotations{}).
		WithFiles(func() bool { return true }, func(s string) string { return s }).
		WithTailnetOnly(true).
		WithLogins(&fakeLogins{allow: map[string]bool{"me@example.com": true}})
	if !s.externalAnswerAvailable("me@example.com") || !s.externalBookmarksAvailable("me@example.com") ||
		!s.externalAnnotateAvailable("me@example.com") || !s.externalFileAvailable(pages["whole"]) {
		t.Fatal("external pages unavailable while an owner is paired")
	}
	owner = 0 // unpaired; the login is still trusted
	if s.externalAnswerAvailable("me@example.com") || s.externalBookmarksAvailable("me@example.com") ||
		s.externalAnnotateAvailable("me@example.com") || s.externalFileAvailable(pages["whole"]) {
		t.Error("external pages still available with no owner paired")
	}
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	c := caller{t: t, url: server.URL}
	login := map[string]string{"Tailscale-User-Login": "me@example.com"}
	for _, path := range []string{"/external/answer?id=whole", "/external/bookmarks", "/external/file?id=whole&path=x.html", "/app?p=whole&from=external-annotate"} {
		if code, _ := c.doText("GET", path, login); code != http.StatusNotFound {
			t.Errorf("%s with no owner paired: %d, want 404", path, code)
		}
	}
	external := map[string]string{"Tailscale-User-Login": "me@example.com", externalAnswerHeader: "1"}
	if code, _ := c.do("GET", "/api/page?id=whole", external, ""); code != http.StatusForbidden {
		t.Errorf("external API with no owner paired: %d, want 403", code)
	}
}
