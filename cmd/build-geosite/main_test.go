package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/metacubex/geo/encoding/v2raygeo"
)

func TestFakeIPFilterRulesetAndGeoSite(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "resouces", "fakeip-filter.txt"))
	if err != nil {
		t.Fatalf("read fakeip-filter.txt: %v", err)
	}
	geoEntries := formatFakeIPForGeoSite(raw)
	if len(geoEntries) < 110 {
		t.Fatalf("expected >= 110 geosite fakeip entries, got %d", len(geoEntries))
	}
	for _, e := range geoEntries {
		if e == "*" || strings.Contains(e, " ") {
			t.Fatalf("invalid geosite entry: %q", e)
		}
	}

	tmpDir := t.TempDir()
	n, err := generateFakeIPRuleset(filepath.Join("..", "..", "resouces", "fakeip-filter.txt"), tmpDir)
	if err != nil {
		t.Fatalf("generateFakeIPRuleset: %v", err)
	}
	if n != 121 {
		t.Fatalf("expected 121 fakeip-filter rules, got %d", n)
	}
	listBytes, err := os.ReadFile(filepath.Join(tmpDir, "fakeip-filter.list"))
	if err != nil {
		t.Fatalf("read fakeip-filter.list: %v", err)
	}
	listLines := strings.Split(strings.TrimSuffix(string(listBytes), "\n"), "\n")
	if len(listLines) != 121 || listLines[0] != "*" {
		t.Fatalf("unexpected fakeip-filter.list count=%d first=%q", len(listLines), listLines[0])
	}
	yamlBytes, err := os.ReadFile(filepath.Join(tmpDir, "fakeip-filter.yaml"))
	if err != nil {
		t.Fatalf("read fakeip-filter.yaml: %v", err)
	}
	if !strings.HasPrefix(string(yamlBytes), "payload:\n  - '*'\n") {
		t.Fatalf("unexpected fakeip-filter.yaml header")
	}
	if !strings.Contains(string(yamlBytes), "  - 'Mijia Cloud'\n") {
		t.Fatalf("missing Mijia Cloud in fakeip-filter.yaml")
	}
}

func TestDedupCNAndProxyMutualExclusivity(t *testing.T) {
	tldCN := map[string]bool{"cn": true, "baidu": true}
	tldNotCN := map[string]bool{"jp": true, "io": true}
	directRoots := map[string]bool{"dji.com": true}
	removeCN := &removalSet{exact: map[string]bool{}, suffix: map[string]bool{"blocked.com": true}}

	cnInput := []string{
		"a.cn",
		"sub.dji.com",
		"example.jp",
		"junk.beer",
		"sub.blocked.com",
		"qq.com",
		"news.qq.com",
	}
	cnOut := dedupCN(cnInput, tldCN, tldNotCN, directRoots, removeCN)
	wantCN := []string{"baidu", "cn", "dji.com", "qq.com"}
	if !reflect.DeepEqual(cnOut, wantCN) {
		t.Fatalf("dedupCN = %v, want %v", cnOut, wantCN)
	}

	removeProxy := &removalSet{exact: map[string]bool{}, suffix: map[string]bool{"weibo.com": true}}
	proxyInput := []string{
		"a.jp",
		"foo.cn",
		"qq.com",
		"sub.weibo.com",
		"google.com",
		"mail.google.com",
	}
	proxyReserve := []string{"full:special.org", "keyword:proxykw"}
	proxyOut := dedupProxy(proxyInput, proxyReserve, tldNotCN, tldCN, removeProxy, cnOut)
	wantProxy := []string{"io", "jp", "google.com", "full:special.org", "keyword:proxykw"}
	if !reflect.DeepEqual(proxyOut, wantProxy) {
		t.Fatalf("dedupProxy = %v, want %v", proxyOut, wantProxy)
	}
}

func TestCompileDataDirAttrsExclusionsAndAffiliations(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("tencent", "qq.com\nsub.qq.com\nwechat.com @!cn\nad.qq.com @ads\n")
	mustWrite("geolocation-cn", "include:tencent @-!cn\n")
	mustWrite("steam", "steampowered.com @cn\nstore.steampowered.com\n")
	mustWrite("aff-src", "extra.example.com &customaff\n")

	sites, err := compileDataDir(dir)
	if err != nil {
		t.Fatalf("compileDataDir: %v", err)
	}
	byCode := make(map[string][]*v2raygeo.Domain)
	for _, s := range sites {
		byCode[s.CountryCode] = s.Domain
	}

	geoCN := byCode["GEOLOCATION-CN"]
	if len(geoCN) != 1 || geoCN[0].Value != "qq.com" {
		t.Fatalf("unexpected GEOLOCATION-CN: %+v", geoCN)
	}

	tencent := byCode["TENCENT"]
	foundWechat := false
	for _, d := range tencent {
		if d.Value == "wechat.com" && len(d.Attribute) == 1 && d.Attribute[0].Key == "!cn" {
			foundWechat = true
		}
		if d.Value == "sub.qq.com" {
			t.Fatalf("sub.qq.com should have been absorbed by qq.com")
		}
	}
	if !foundWechat {
		t.Fatalf("expected wechat.com @!cn in TENCENT, got %+v", tencent)
	}

	aff := byCode["CUSTOMAFF"]
	if len(aff) != 1 || aff[0].Value != "extra.example.com" {
		t.Fatalf("expected affiliation entry in CUSTOMAFF, got %+v", aff)
	}
}

func TestCleanAdsAndTagNotCNAndSteamCN(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("category-ads-all", "include:sentry\ninclude:good\nkept.ad.com\nremove.me.com\n")
	mustWrite("tencent", "wechat.com\nbeacon.qq.com @ads\nqq.com\n")
	mustWrite("steam", "steamcontent.com\nsteamxcontent.com\n")

	rs := &removalSet{
		exact:  map[string]bool{"include:sentry": true},
		suffix: map[string]bool{"remove.me.com": true, "beacon.qq.com": true},
	}
	if err := cleanAdsDirectory(dir, rs); err != nil {
		t.Fatalf("cleanAdsDirectory: %v", err)
	}
	adsBytes, _ := os.ReadFile(filepath.Join(dir, "category-ads-all"))
	if strings.Contains(string(adsBytes), "include:sentry") || strings.Contains(string(adsBytes), "remove.me.com") {
		t.Fatalf("ads cleanup failed: %s", string(adsBytes))
	}
	if !strings.Contains(string(adsBytes), "include:good") || !strings.Contains(string(adsBytes), "kept.ad.com") {
		t.Fatalf("ads cleanup removed unintended lines: %s", string(adsBytes))
	}

	tencentBytes, _ := os.ReadFile(filepath.Join(dir, "tencent"))
	if strings.Contains(string(tencentBytes), "@ads") {
		t.Fatalf("@ads attribute should be stripped from beacon.qq.com: %s", string(tencentBytes))
	}

	notCNPath := filepath.Join(t.TempDir(), "not-cn.txt")
	_ = os.WriteFile(notCNPath, []byte("wechat.com\n"), 0o644)
	tagged, err := tagNotCNDirectory(dir, notCNPath)
	if err != nil || tagged != 1 {
		t.Fatalf("tagNotCNDirectory tagged=%d err=%v", tagged, err)
	}
	tencentBytes, _ = os.ReadFile(filepath.Join(dir, "tencent"))
	if !strings.Contains(string(tencentBytes), "wechat.com @!cn") {
		t.Fatalf("wechat.com should be tagged @!cn: %s", string(tencentBytes))
	}

	if err := mergeSteamCN(filepath.Join(dir, "steam"), []string{"steamcontent.com"}); err != nil {
		t.Fatalf("mergeSteamCN: %v", err)
	}
	steamBytes, _ := os.ReadFile(filepath.Join(dir, "steam"))
	if !strings.Contains(string(steamBytes), "steamcontent.com @cn") {
		t.Fatalf("steamcontent.com should have @cn: %s", string(steamBytes))
	}
	if strings.Contains(string(steamBytes), "steamxcontent.com @cn") {
		t.Fatalf("steamxcontent.com must not be matched by dot wildcard: %s", string(steamBytes))
	}
}

func TestFetchAllConcurrent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a":
			_, _ = w.Write([]byte("alpha"))
		case "/b":
			_, _ = w.Write([]byte("beta"))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	res, err := fetchAll(map[string]string{"a": srv.URL + "/a", "b": srv.URL + "/b"}, 1)
	if err != nil {
		t.Fatalf("fetchAll success case failed: %v", err)
	}
	if string(res["a"]) != "alpha" || string(res["b"]) != "beta" {
		t.Fatalf("unexpected fetchAll results: %q %q", res["a"], res["b"])
	}

	if _, err := fetchAll(map[string]string{"a": srv.URL + "/a", "bad": srv.URL + "/bad"}, 1); err == nil {
		t.Fatalf("expected error on HTTP 500 response")
	}
}
