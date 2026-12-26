package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/metacubex/geo/convert"
	"github.com/metacubex/geo/encoding/v2raygeo"
	"google.golang.org/protobuf/proto"
)

const (
	chinaDomainsURL  = "https://raw.githubusercontent.com/felixonmars/dnsmasq-china-list/master/accelerated-domains.china.conf"
	googleDomainsURL = "https://raw.githubusercontent.com/felixonmars/dnsmasq-china-list/master/google.china.conf"
	appleDomainsURL  = "https://raw.githubusercontent.com/felixonmars/dnsmasq-china-list/master/apple.china.conf"
	customProxyURL   = "https://raw.githubusercontent.com/Loyalsoldier/domain-list-custom/release/geolocation-!cn.txt"
	winSpyURL        = "https://raw.githubusercontent.com/crazy-max/WindowsSpyBlocker/master/data/hosts/spy.txt"
	winUpdateURL     = "https://raw.githubusercontent.com/crazy-max/WindowsSpyBlocker/master/data/hosts/update.txt"
	winExtraURL      = "https://raw.githubusercontent.com/crazy-max/WindowsSpyBlocker/master/data/hosts/extra.txt"
	steamCNURL       = "https://raw.githubusercontent.com/blackmatrix7/ios_rule_script/master/rule/Clash/SteamCN/SteamCN.list"
	biliIntlURL      = "https://raw.githubusercontent.com/xishang0128/rules/main/biliintl.list"
	oneDriveURL      = "https://raw.githubusercontent.com/blackmatrix7/ios_rule_script/master/rule/Clash/OneDrive/OneDrive.list"
	sharePointURL    = "https://raw.githubusercontent.com/xishang0128/rules/main/sharepoint.list"
	privateTrackURL  = "https://raw.githubusercontent.com/blackmatrix7/ios_rule_script/master/rule/Clash/PrivateTracker/PrivateTracker.list"
	xiu2TrackersURL  = "https://raw.githubusercontent.com/XIU2/TrackersListCollection/master/all.txt"
	httpDNSURL       = "https://raw.githubusercontent.com/blackmatrix7/ios_rule_script/master/rule/Clash/BlockHttpDNS/BlockHttpDNS.list"
	communityTarURL  = "https://github.com/v2fly/domain-list-community/archive/refs/heads/master.tar.gz"
)

var (
	dnsmasqRe    = regexp.MustCompile(`^server=/([^/]+)/`)
	adsAttrRe    = regexp.MustCompile(`\s+@ads\b`)
	trackerTLDRe = regexp.MustCompile(`\.[A-Za-z]`)
)

var liteBuiltinTags = map[string]bool{
	"abema":           true,
	"apple":           true,
	"bahamut":         true,
	"bilibili":        true,
	"biliintl":        true,
	"category-ads":    true,
	"cloudflare":      true,
	"cn":              true,
	"ehentai":         true,
	"fakeip-filter":   true,
	"geolocation-!cn": true,
	"geolocation-cn":  true,
	"gfw":             true,
	"github":          true,
	"google":          true,
	"microsoft":       true,
	"netflix":         true,
	"onedrive":        true,
	"openai":          true,
	"pixiv":           true,
	"private":         true,
	"spotify":         true,
	"telegram":        true,
	"tiktok":          true,
	"twitter":         true,
	"youtube":         true,
}

type trieNode struct {
	children map[string]*trieNode
	isLeaf   bool
	isExact  bool
}

func newTrieNode() *trieNode {
	return &trieNode{children: make(map[string]*trieNode)}
}

func (n *trieNode) insertLeaf(domain string) bool {
	parts := strings.Split(strings.ToLower(domain), ".")
	curr := n
	for i := len(parts) - 1; i >= 0; i-- {
		part := parts[i]
		if curr.isLeaf {
			return false
		}
		if curr.children[part] == nil {
			curr.children[part] = newTrieNode()
		}
		curr = curr.children[part]
	}
	if curr.isLeaf {
		return false
	}
	curr.isLeaf = true
	curr.children = make(map[string]*trieNode)
	return true
}

func (n *trieNode) insertRule(domain string, isFull bool) bool {
	parts := strings.Split(strings.ToLower(domain), ".")
	curr := n
	for i := len(parts) - 1; i >= 0; i-- {
		part := parts[i]
		if curr.isLeaf {
			return false
		}
		if curr.children[part] == nil {
			curr.children[part] = newTrieNode()
		}
		curr = curr.children[part]
	}
	if curr.isLeaf {
		return false
	}
	if isFull {
		if curr.isExact {
			return false
		}
		curr.isExact = true
		return true
	}
	curr.isLeaf = true
	curr.children = make(map[string]*trieNode)
	return true
}

type removalSet struct {
	exact  map[string]bool
	suffix map[string]bool
}

func loadRemovalSet(path string) *removalSet {
	rs := &removalSet{
		exact:  make(map[string]bool),
		suffix: make(map[string]bool),
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return rs
	}
	for _, line := range strings.Split(string(b), "\n") {
		clean := strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		if clean == "" {
			continue
		}
		isFull := strings.HasPrefix(clean, "full:")
		for _, p := range []string{"full:", "domain:", "regexp:", "keyword:", "+."} {
			if strings.HasPrefix(clean, p) {
				clean = clean[len(p):]
				break
			}
		}
		dom := strings.ToLower(strings.TrimSpace(strings.SplitN(clean, " @", 2)[0]))
		if dom == "" {
			continue
		}
		if isFull || !strings.Contains(dom, ".") {
			rs.exact[dom] = true
		} else {
			rs.suffix[dom] = true
		}
	}
	return rs
}

func (rs *removalSet) matches(domain string) bool {
	if rs == nil {
		return false
	}
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return false
	}
	if rs.exact[d] || rs.suffix[d] {
		return true
	}
	parts := strings.Split(d, ".")
	for i := 1; i < len(parts)-1; i++ {
		if rs.suffix[strings.Join(parts[i:], ".")] {
			return true
		}
	}
	return false
}

func (rs *removalSet) empty() bool {
	return rs == nil || (len(rs.exact) == 0 && len(rs.suffix) == 0)
}

func loadTLDSet(path string) map[string]bool {
	set := make(map[string]bool)
	b, err := os.ReadFile(path)
	if err != nil {
		return set
	}
	for _, line := range strings.Split(string(b), "\n") {
		clean := strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		clean = strings.ToLower(strings.TrimPrefix(clean, "domain:"))
		clean = strings.TrimSpace(clean)
		if clean != "" {
			set[clean] = true
		}
	}
	return set
}

func loadPlainLines(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		clean := strings.TrimSpace(line)
		if clean != "" {
			out = append(out, clean)
		}
	}
	return out
}

func extractDomainFromLine(raw string) string {
	clean := strings.TrimSpace(strings.SplitN(raw, "#", 2)[0])
	if clean == "" || strings.HasPrefix(clean, "include:") {
		return ""
	}
	dom := strings.SplitN(clean, " @", 2)[0]
	dom = strings.SplitN(dom, ":@", 2)[0]
	dom = strings.TrimSpace(dom)
	for _, p := range []string{"full:", "domain:", "regexp:", "keyword:", "+."} {
		if strings.HasPrefix(dom, p) {
			dom = dom[len(p):]
			break
		}
	}
	return strings.TrimSpace(dom)
}

func parseDedupRule(raw string) (prefix, domain, attr string) {
	clean := strings.TrimSpace(strings.SplitN(raw, "#", 2)[0])
	if clean == "" {
		return "", "", ""
	}
	domain = clean
	for _, p := range []string{"full:", "domain:", "regexp:", "keyword:"} {
		if strings.HasPrefix(clean, p) {
			prefix = p
			domain = clean[len(p):]
			break
		}
	}
	if idx := strings.Index(domain, " @"); idx != -1 {
		attr = " @" + strings.TrimSpace(domain[idx+2:])
		domain = strings.TrimSpace(domain[:idx])
	}
	return prefix, strings.ToLower(strings.TrimSpace(domain)), attr
}

func isValidDomainLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 {
		return false
	}
	c0 := label[0]
	if !((c0 >= 'a' && c0 <= 'z') || (c0 >= 'A' && c0 <= 'Z') || (c0 >= '0' && c0 <= '9')) {
		return false
	}
	for i := 1; i < len(label); i++ {
		c := label[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func extractValidDomain(line string, minLen int, requireDot bool) string {
	s := strings.TrimSpace(line)
	if len(s) < minLen || len(s) > 255 {
		return ""
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			break
		}
	}
	cand := b.String()
	if len(cand) < minLen || len(cand) > 255 {
		return ""
	}
	parts := strings.Split(cand, ".")
	if requireDot && len(parts) < 2 {
		return ""
	}
	for _, p := range parts {
		if !isValidDomainLabel(p) {
			return ""
		}
	}
	return cand
}

func fetchAll(urls map[string]string, attempts int) (map[string][]byte, error) {
	type result struct {
		key  string
		data []byte
		err  error
	}
	ch := make(chan result, len(urls))
	var wg sync.WaitGroup
	for k, u := range urls {
		wg.Add(1)
		go func(key, url string) {
			defer wg.Done()
			b, err := fetchWithRetry(url, attempts)
			ch <- result{key: key, data: b, err: err}
		}(k, u)
	}
	wg.Wait()
	close(ch)

	out := make(map[string][]byte, len(urls))
	var errs []error
	for r := range ch {
		if r.err != nil {
			errs = append(errs, r.err)
			continue
		}
		out[r.key] = r.data
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

func fetchWithRetry(url string, attempts int) ([]byte, error) {
	client := &http.Client{Timeout: 60 * time.Second}
	var lastErr error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			time.Sleep(time.Duration(i*2) * time.Second)
		}
		resp, err := client.Get(url)
		if err != nil {
			lastErr = err
			continue
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("HTTP %d for %s", resp.StatusCode, url)
			continue
		}
		return body, nil
	}
	return nil, fmt.Errorf("fetch %s failed after %d attempts: %w", url, attempts, lastErr)
}

func parseDnsmasqDomains(raw []byte) []string {
	var out []string
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		if m := dnsmasqRe.FindStringSubmatch(strings.TrimSpace(scanner.Text())); len(m) == 2 {
			out = append(out, m[1])
		}
	}
	return out
}

func parseClashLines(raw []byte) []string {
	var out []string
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		l := strings.TrimSpace(scanner.Text())
		l = strings.TrimLeft(l, " \t")
		if strings.HasPrefix(l, "-") {
			l = strings.TrimSpace(l[1:])
		}
		l = strings.ReplaceAll(l, `"`, "")
		l = strings.ReplaceAll(l, `'`, "")
		switch {
		case strings.HasPrefix(l, "DOMAIN,"):
			dom := firstRuleToken(strings.TrimPrefix(l, "DOMAIN,"))
			if dom != "" {
				out = append(out, "full:"+dom)
			}
		case strings.HasPrefix(l, "DOMAIN-SUFFIX,"):
			dom := firstRuleToken(strings.TrimPrefix(l, "DOMAIN-SUFFIX,"))
			if dom != "" {
				out = append(out, dom)
			}
		case strings.HasPrefix(l, "DOMAIN-KEYWORD,"):
			kw := firstRuleToken(strings.TrimPrefix(l, "DOMAIN-KEYWORD,"))
			if kw != "" {
				out = append(out, "keyword:"+kw)
			}
		}
	}
	return out
}

func parseSteamCNLines(raw []byte) []string {
	var out []string
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		l := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(l, "-") {
			l = strings.TrimSpace(l[1:])
		}
		l = strings.ReplaceAll(l, `"`, "")
		l = strings.ReplaceAll(l, `'`, "")
		switch {
		case strings.HasPrefix(l, "DOMAIN,"):
			dom := firstRuleToken(strings.TrimPrefix(l, "DOMAIN,"))
			if dom != "" {
				out = append(out, dom)
			}
		case strings.HasPrefix(l, "DOMAIN-SUFFIX,"):
			dom := firstRuleToken(strings.TrimPrefix(l, "DOMAIN-SUFFIX,"))
			if dom != "" {
				out = append(out, dom)
			}
		case strings.HasPrefix(l, "DOMAIN-KEYWORD,"):
			kw := firstRuleToken(strings.TrimPrefix(l, "DOMAIN-KEYWORD,"))
			if kw != "" {
				out = append(out, "keyword:"+kw)
			}
		}
	}
	return out
}

func firstRuleToken(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' || s[i] == ',' || s[i] == '#' {
			return s[:i]
		}
	}
	return s
}

func parseCustomProxy(raw []byte) (domains []string, reserved []string) {
	seenRes := make(map[string]bool)
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.Contains(line, ":@cn") {
			continue
		}
		if strings.HasPrefix(line, "domain:") {
			rest := strings.TrimPrefix(line, "domain:")
			val := strings.SplitN(rest, ":", 2)[0]
			if val != "" {
				domains = append(domains, val)
			}
			continue
		}
		for _, p := range []string{"full:", "regexp:", "keyword:"} {
			if strings.HasPrefix(line, p) {
				rest := strings.TrimPrefix(line, p)
				val := strings.SplitN(rest, ":", 2)[0]
				if val != "" {
					entry := p + val
					key := strings.ToLower(entry)
					if !seenRes[key] {
						seenRes[key] = true
						reserved = append(reserved, entry)
					}
				}
				break
			}
		}
	}
	sort.Slice(reserved, func(i, j int) bool {
		return strings.ToLower(reserved[i]) < strings.ToLower(reserved[j])
	})
	return domains, reserved
}

func parseHosts0000(raw []byte) []string {
	var out []string
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.Contains(line, "0.0.0.0") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			out = append(out, fields[1])
		}
	}
	return out
}

func parseXIU2Trackers(raw []byte) []string {
	var out []string
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		l := strings.TrimSpace(scanner.Text())
		if l == "" || !trackerTLDRe.MatchString(l) || strings.Contains(l, "tracker") {
			continue
		}
		if idx := strings.LastIndex(l, "://"); idx != -1 {
			l = l[idx+3:]
		}
		if idx := strings.Index(l, ":"); idx != -1 && strings.Contains(l[idx:], "/") {
			l = l[:idx]
		} else if idx := strings.Index(l, "/"); idx != -1 {
			l = l[:idx]
		}
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

func dedupPlainDomains(lines []string) []string {
	seen := make(map[string]bool, len(lines))
	unique := make([]string, 0, len(lines))
	for _, l := range lines {
		s := strings.TrimSpace(l)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		low := strings.ToLower(s)
		if !seen[low] {
			seen[low] = true
			unique = append(unique, low)
		}
	}
	sort.Slice(unique, func(i, j int) bool {
		ci := strings.Count(unique[i], ".")
		cj := strings.Count(unique[j], ".")
		if ci != cj {
			return ci < cj
		}
		return unique[i] < unique[j]
	})
	tree := newTrieNode()
	out := make([]string, 0, len(unique))
	for _, d := range unique {
		if tree.insertLeaf(d) {
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

func filterRemoved(lines []string, rs *removalSet) []string {
	if rs.empty() {
		return lines
	}
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		raw := strings.TrimSpace(l)
		if raw == "" {
			continue
		}
		dom := extractDomainFromLine(raw)
		if dom != "" && rs.matches(dom) {
			continue
		}
		out = append(out, raw)
	}
	return out
}

type dedupItem struct {
	prefix string
	domain string
	attr   string
	entry  string
}

func dedupCN(input []string, tldCN, tldNotCN, directRoots map[string]bool, removeSet *removalSet) []string {
	rootTrie := newTrieNode()
	var outRoots []string
	seen := make(map[string]bool)

	sortedTLDCN := sortedKeys(tldCN)
	for _, tld := range sortedTLDCN {
		if !removeSet.matches(tld) {
			seen[tld] = true
			outRoots = append(outRoots, tld)
			rootTrie.insertLeaf(tld)
		}
	}
	for _, root := range sortedKeys(directRoots) {
		if !seen[root] && !removeSet.matches(root) {
			seen[root] = true
			outRoots = append(outRoots, root)
			rootTrie.insertLeaf(root)
		}
	}

	var parsed []dedupItem
	var special []string
	for _, raw := range input {
		prefix, domain, attr := parseDedupRule(raw)
		if domain == "" || removeSet.matches(domain) {
			continue
		}
		if prefix == "regexp:" || prefix == "keyword:" {
			s := strings.TrimSpace(raw)
			if !seen[s] {
				seen[s] = true
				special = append(special, s)
			}
			continue
		}
		parts := strings.Split(domain, ".")
		if len(parts) <= 1 {
			continue
		}
		tld := parts[len(parts)-1]
		if tld == "beer" || tldCN[tld] || tldNotCN[tld] {
			continue
		}
		entry := strings.TrimSpace(prefix + domain + attr)
		if entry != "" && !seen[entry] {
			seen[entry] = true
			parsed = append(parsed, dedupItem{prefix, domain, attr, entry})
		}
	}

	sort.SliceStable(parsed, func(i, j int) bool {
		ci := strings.Count(parsed[i].domain, ".")
		cj := strings.Count(parsed[j].domain, ".")
		if ci != cj {
			return ci < cj
		}
		fi := parsed[i].prefix == "full:"
		fj := parsed[j].prefix == "full:"
		if fi != fj {
			return !fi
		}
		return parsed[i].domain < parsed[j].domain
	})

	var retained []string
	for _, it := range parsed {
		if rootTrie.insertRule(it.domain, it.prefix == "full:") {
			retained = append(retained, it.entry)
		}
	}
	out := make([]string, 0, len(outRoots)+len(retained)+len(special))
	out = append(out, outRoots...)
	out = append(out, retained...)
	out = append(out, special...)
	return out
}

func dedupProxy(input, reserve []string, tldNotCN, tldCN map[string]bool, removeSet *removalSet, cnList []string) []string {
	tldCNWithCN := make(map[string]bool, len(tldCN)+1)
	for k := range tldCN {
		tldCNWithCN[k] = true
	}
	tldCNWithCN["cn"] = true

	cnRoots := make(map[string]bool, len(cnList))
	for _, line := range cnList {
		pfx, d, _ := parseDedupRule(line)
		if d != "" && (pfx == "" || pfx == "domain:" || pfx == "+.") {
			cnRoots[d] = true
		}
	}

	rootTrie := newTrieNode()
	sortedTLDNotCN := sortedKeys(tldNotCN)
	for _, tld := range sortedTLDNotCN {
		rootTrie.insertLeaf(tld)
	}

	combined := make([]string, 0, len(input)+len(reserve))
	combined = append(combined, input...)
	combined = append(combined, reserve...)

	var parsed []dedupItem
	var special []string
	seen := make(map[string]bool)
	for _, raw := range combined {
		prefix, domain, attr := parseDedupRule(raw)
		if domain == "" || removeSet.matches(domain) {
			continue
		}
		if prefix == "regexp:" || prefix == "keyword:" {
			s := strings.TrimSpace(raw)
			if !seen[s] {
				seen[s] = true
				special = append(special, s)
			}
			continue
		}
		parts := strings.Split(domain, ".")
		if len(parts) <= 1 {
			continue
		}
		tld := parts[len(parts)-1]
		if tldCNWithCN[tld] {
			continue
		}
		if cnRoots[domain] && (prefix == "" || prefix == "domain:" || prefix == "+.") {
			continue
		}
		entry := strings.TrimSpace(prefix + domain + attr)
		if !seen[entry] {
			seen[entry] = true
			parsed = append(parsed, dedupItem{prefix, domain, attr, entry})
		}
	}

	sort.SliceStable(parsed, func(i, j int) bool {
		ci := strings.Count(parsed[i].domain, ".")
		cj := strings.Count(parsed[j].domain, ".")
		if ci != cj {
			return ci < cj
		}
		fi := parsed[i].prefix == "full:"
		fj := parsed[j].prefix == "full:"
		if fi != fj {
			return !fi
		}
		return parsed[i].domain < parsed[j].domain
	})

	var retained []string
	for _, it := range parsed {
		if rootTrie.insertRule(it.domain, it.prefix == "full:") {
			retained = append(retained, it.entry)
		}
	}
	out := make([]string, 0, len(sortedTLDNotCN)+len(retained)+len(special))
	out = append(out, sortedTLDNotCN...)
	out = append(out, retained...)
	out = append(out, special...)
	return out
}

func formatFakeIPForGeoSite(raw []byte) []string {
	var out []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		if line == "" || line == "*" || strings.Contains(line, " ") {
			continue
		}
		var entry string
		switch {
		case strings.HasPrefix(line, "*."):
			domain := line[2:]
			if strings.Contains(domain, "*") {
				entry = "regexp:^" + strings.ReplaceAll(regexp.QuoteMeta(line), `\*`, ".*") + "$"
			} else {
				entry = domain
			}
		case strings.HasPrefix(line, "+."):
			domain := line[2:]
			if strings.Contains(domain, "*") {
				entry = "regexp:^(.*\\.)?" + strings.ReplaceAll(regexp.QuoteMeta(domain), `\*`, ".*") + "$"
			} else {
				entry = domain
			}
		case strings.Contains(line, "*"):
			entry = "regexp:^" + strings.ReplaceAll(regexp.QuoteMeta(line), `\*`, ".*") + "$"
		default:
			entry = "full:" + line
		}
		if !seen[entry] {
			seen[entry] = true
			out = append(out, entry)
		}
	}
	return out
}

func generateFakeIPRuleset(inputPath, outDir string) (int, error) {
	raw, err := os.ReadFile(inputPath)
	if err != nil {
		return 0, err
	}
	var rules []string
	for _, line := range strings.Split(string(raw), "\n") {
		s := strings.TrimSpace(line)
		if s != "" && !strings.HasPrefix(s, "#") {
			rules = append(rules, s)
		}
	}
	if len(rules) == 0 {
		return 0, errors.New("fakeip-filter input produced 0 rules")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return 0, err
	}
	listContent := strings.Join(rules, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(outDir, "fakeip-filter.list"), []byte(listContent), 0o644); err != nil {
		return 0, err
	}
	var yamlBuf strings.Builder
	yamlBuf.WriteString("payload:\n")
	for _, r := range rules {
		yamlBuf.WriteString("  - '")
		yamlBuf.WriteString(r)
		yamlBuf.WriteString("'\n")
	}
	if err := os.WriteFile(filepath.Join(outDir, "fakeip-filter.yaml"), []byte(yamlBuf.String()), 0o644); err != nil {
		return 0, err
	}
	return len(rules), nil
}

func cleanAdsDirectory(dataDir string, rs *removalSet) error {
	if rs.empty() {
		return nil
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fpath := filepath.Join(dataDir, e.Name())
		rawBytes, err := os.ReadFile(fpath)
		if err != nil {
			return err
		}
		lname := strings.ToLower(e.Name())
		isAdsCat := lname == "category-ads" || lname == "category-ads-all"
		lines := strings.Split(strings.ReplaceAll(string(rawBytes), "\r\n", "\n"), "\n")
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		modified := false
		kept := make([]string, 0, len(lines))
		for _, line := range lines {
			noComment := strings.ToLower(strings.TrimSpace(strings.SplitN(line, "#", 2)[0]))
			if isAdsCat && rs.exact[noComment] {
				modified = true
				continue
			}
			dom := extractDomainFromLine(line)
			if dom != "" && rs.matches(dom) {
				if isAdsCat {
					modified = true
					continue
				}
				if strings.Contains(line, "@ads") {
					line = adsAttrRe.ReplaceAllString(line, "")
					modified = true
				}
			}
			kept = append(kept, line)
		}
		if modified {
			if err := os.WriteFile(fpath, []byte(strings.Join(kept, "\n")+"\n"), 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

func removeFromFile(fpath string, rs *removalSet) error {
	if rs.empty() {
		return nil
	}
	b, err := os.ReadFile(fpath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		raw := strings.TrimSpace(line)
		if raw == "" {
			continue
		}
		dom := extractDomainFromLine(raw)
		if dom != "" && rs.matches(dom) {
			continue
		}
		kept = append(kept, raw)
	}
	return os.WriteFile(fpath, []byte(strings.Join(kept, "\n")+"\n"), 0o644)
}

func tagNotCNDirectory(dataDir, listPath string) (int, error) {
	b, err := os.ReadFile(listPath)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	targets := make(map[string]bool)
	for _, line := range strings.Split(string(b), "\n") {
		clean := strings.ToLower(strings.TrimSpace(strings.SplitN(line, "#", 2)[0]))
		if clean != "" {
			targets[clean] = true
		}
	}
	if len(targets) == 0 {
		return 0, nil
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fpath := filepath.Join(dataDir, e.Name())
		rawBytes, err := os.ReadFile(fpath)
		if err != nil {
			return total, err
		}
		lines := strings.Split(strings.ReplaceAll(string(rawBytes), "\r\n", "\n"), "\n")
		changed := 0
		for i, line := range lines {
			body, comment, hasComment := strings.Cut(line, "#")
			parts := strings.Fields(body)
			if len(parts) == 0 || strings.HasPrefix(parts[0], "include:") {
				continue
			}
			tok := strings.ToLower(parts[0])
			var val string
			switch {
			case strings.HasPrefix(tok, "domain:"):
				val = strings.TrimPrefix(tok, "domain:")
			case strings.HasPrefix(tok, "full:"):
				val = strings.TrimPrefix(tok, "full:")
			case strings.Contains(tok, ":"):
				continue
			default:
				val = tok
			}
			if !targets[val] {
				continue
			}
			if slices.Contains(parts[1:], "@!cn") {
				continue
			}
			tagged := strings.Join(append(parts, "@!cn"), " ")
			if hasComment {
				tagged += " #" + comment
			}
			lines[i] = tagged
			changed++
		}
		if changed > 0 {
			total += changed
			if err := os.WriteFile(fpath, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
				return total, err
			}
		}
	}
	return total, nil
}

func mergeSteamCN(steamPath string, steamCNRules []string) error {
	b, err := os.ReadFile(steamPath)
	if err != nil {
		return err
	}
	targetMap := make(map[string]bool, len(steamCNRules))
	for _, r := range steamCNRules {
		r = strings.ToLower(strings.TrimSpace(r))
		if r != "" {
			targetMap[r] = true
		}
	}
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	for i, line := range lines {
		body, comment, hasComment := strings.Cut(line, "#")
		parts := strings.Fields(body)
		if len(parts) == 0 || strings.HasPrefix(parts[0], "include:") {
			continue
		}
		if slices.Contains(parts[1:], "@cn") {
			continue
		}
		ruleTok := strings.ToLower(parts[0])
		plainDom := strings.ToLower(extractDomainFromLine(parts[0]))
		if targetMap[ruleTok] || (plainDom != "" && targetMap[plainDom]) {
			updated := strings.Join(append(parts, "@cn"), " ")
			if hasComment {
				updated += " #" + comment
			}
			lines[i] = updated
		}
	}
	return os.WriteFile(steamPath, []byte(strings.Join(lines, "\n")), 0o644)
}

type siteInclusion struct {
	source    string
	mustAttrs []string
	banAttrs  []string
}

var defaultExcludeAttrs = map[string]map[string]bool{
	"CN":              {"!cn": true, "ads": true},
	"GEOLOCATION-CN":  {"!cn": true, "ads": true},
	"GEOLOCATION-!CN": {"cn": true, "ads": true},
}

type siteEntry struct {
	dType v2raygeo.Domain_Type
	val   string
	attrs []string
}

type rawSiteList struct {
	name       string
	entries    []siteEntry
	inclusions []siteInclusion
	resolving  bool
	resolved   bool
	flat       []siteEntry
}

func compileDataDir(dataDir string) ([]*v2raygeo.GeoSite, error) {
	dirEntries, err := os.ReadDir(dataDir)
	if err != nil {
		return nil, err
	}
	lists := make(map[string]*rawSiteList, len(dirEntries))
	getOrCreate := func(name string) *rawSiteList {
		up := strings.ToUpper(name)
		if l, ok := lists[up]; ok {
			return l
		}
		l := &rawSiteList{name: up}
		lists[up] = l
		return l
	}

	for _, de := range dirEntries {
		if de.IsDir() {
			continue
		}
		fpath := filepath.Join(dataDir, de.Name())
		f, err := os.Open(fpath)
		if err != nil {
			return nil, err
		}
		sl := getOrCreate(de.Name())
		scanner := bufio.NewScanner(f)
		buf := make([]byte, 0, 256*1024)
		scanner.Buffer(buf, 4*1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(strings.SplitN(scanner.Text(), "#", 2)[0])
			if line == "" {
				continue
			}
			if strings.HasPrefix(line, "include:") {
				rest := strings.TrimSpace(strings.TrimPrefix(line, "include:"))
				parts := strings.Split(rest, "@")
				src := strings.ToUpper(strings.TrimSpace(parts[0]))
				if src == "" {
					continue
				}
				inc := siteInclusion{source: src}
				for _, a := range parts[1:] {
					a = strings.ToLower(strings.TrimSpace(a))
					if a == "" {
						continue
					}
					if b, ok := strings.CutPrefix(a, "-"); ok {
						inc.banAttrs = append(inc.banAttrs, b)
					} else {
						inc.mustAttrs = append(inc.mustAttrs, a)
					}
				}
				sl.inclusions = append(sl.inclusions, inc)
				continue
			}
			entry, affs, err := parseV2FlyEntryLine(line)
			if err != nil {
				f.Close()
				return nil, fmt.Errorf("%s: %w", de.Name(), err)
			}
			if entry.val == "" {
				continue
			}
			sl.entries = append(sl.entries, entry)
			for _, aff := range affs {
				al := getOrCreate(aff)
				al.entries = append(al.entries, entry)
			}
		}
		scanErr := scanner.Err()
		f.Close()
		if scanErr != nil {
			return nil, scanErr
		}
	}

	var resolve func(name string) (*rawSiteList, error)
	resolve = func(name string) (*rawSiteList, error) {
		sl, ok := lists[name]
		if !ok {
			return nil, fmt.Errorf("included list %q not found", name)
		}
		if sl.resolved {
			return sl, nil
		}
		if sl.resolving {
			return nil, fmt.Errorf("circular inclusion detected at %q", name)
		}
		sl.resolving = true
		defer func() { sl.resolving = false }()

		flat := make([]siteEntry, 0, len(sl.entries))
		flat = append(flat, sl.entries...)
		for _, inc := range sl.inclusions {
			child, err := resolve(inc.source)
			if err != nil {
				return nil, fmt.Errorf("%s -> %w", name, err)
			}
			if len(inc.mustAttrs) == 0 && len(inc.banAttrs) == 0 {
				flat = append(flat, child.flat...)
				continue
			}
			for _, e := range child.flat {
				if matchesInclusionAttrs(e.attrs, inc.mustAttrs, inc.banAttrs) {
					flat = append(flat, e)
				}
			}
		}
		sl.flat = flat
		sl.resolved = true
		return sl, nil
	}

	names := make([]string, 0, len(lists))
	for name := range lists {
		names = append(names, name)
	}
	sort.Strings(names)

	siteList := make([]*v2raygeo.GeoSite, 0, len(names))
	for _, name := range names {
		sl, err := resolve(name)
		if err != nil {
			return nil, err
		}
		var plainFull, plainDomain, plainRegex, plainKeyword, withAttrs []siteEntry
		for _, e := range sl.flat {
			if len(e.attrs) > 0 {
				withAttrs = append(withAttrs, e)
				continue
			}
			switch e.dType {
			case v2raygeo.Domain_Full:
				plainFull = append(plainFull, e)
			case v2raygeo.Domain_Domain:
				plainDomain = append(plainDomain, e)
			case v2raygeo.Domain_Regex:
				plainRegex = append(plainRegex, e)
			case v2raygeo.Domain_Plain:
				if strings.TrimSpace(e.val) != "" {
					plainKeyword = append(plainKeyword, e)
				}
			}
		}

		sort.SliceStable(plainDomain, func(i, j int) bool {
			ci := strings.Count(plainDomain[i].val, ".")
			cj := strings.Count(plainDomain[j].val, ".")
			if ci != cj {
				return ci < cj
			}
			return plainDomain[i].val < plainDomain[j].val
		})
		tree := newTrieNode()
		var uniqueDomain []*v2raygeo.Domain
		for _, e := range plainDomain {
			if tree.insertLeaf(e.val) {
				uniqueDomain = append(uniqueDomain, &v2raygeo.Domain{Type: e.dType, Value: e.val})
			}
		}

		var domains []*v2raygeo.Domain
		seenSimple := make(map[string]bool)
		addSimple := func(items []siteEntry) {
			for _, e := range items {
				key := fmt.Sprintf("%d:%s", e.dType, e.val)
				if !seenSimple[key] {
					seenSimple[key] = true
					domains = append(domains, &v2raygeo.Domain{Type: e.dType, Value: e.val})
				}
			}
		}
		addSimple(plainFull)
		domains = append(domains, uniqueDomain...)
		addSimple(plainRegex)
		addSimple(plainKeyword)

		seenAttr := make(map[string]bool)
		excludedSet := defaultExcludeAttrs[name]
		for _, e := range withAttrs {
			if len(excludedSet) > 0 && hasAnyExcludedAttr(e.attrs, excludedSet) {
				continue
			}
			attrsCopy := append([]string(nil), e.attrs...)
			sort.Strings(attrsCopy)
			key := fmt.Sprintf("%d:%s:%s", e.dType, e.val, strings.Join(attrsCopy, ","))
			if seenAttr[key] {
				continue
			}
			seenAttr[key] = true
			protoAttrs := make([]*v2raygeo.Domain_Attribute, 0, len(attrsCopy))
			for _, a := range attrsCopy {
				protoAttrs = append(protoAttrs, &v2raygeo.Domain_Attribute{
					Key:        a,
					TypedValue: &v2raygeo.Domain_Attribute_BoolValue{BoolValue: true},
				})
			}
			domains = append(domains, &v2raygeo.Domain{
				Type:      e.dType,
				Value:     e.val,
				Attribute: protoAttrs,
			})
		}

		if len(domains) > 0 {
			siteList = append(siteList, &v2raygeo.GeoSite{
				CountryCode: name,
				Domain:      domains,
			})
		}
	}
	return siteList, nil
}

func matchesInclusionAttrs(entryAttrs, mustAttrs, banAttrs []string) bool {
	if len(mustAttrs) > 0 {
		matched := false
		for _, m := range mustAttrs {
			if slices.Contains(entryAttrs, m) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, b := range banAttrs {
		if slices.Contains(entryAttrs, b) {
			return false
		}
	}
	return true
}

func hasAnyExcludedAttr(entryAttrs []string, excluded map[string]bool) bool {
	for _, a := range entryAttrs {
		if excluded[a] {
			return true
		}
	}
	return false
}

func parseV2FlyEntryLine(line string) (siteEntry, []string, error) {
	tokens := strings.Fields(line)
	if len(tokens) == 0 {
		return siteEntry{}, nil, nil
	}
	mainTok := tokens[0]
	var attrs []string
	var affs []string

	if idx := strings.Index(mainTok, ":@"); idx != -1 {
		attrPart := mainTok[idx+2:]
		mainTok = mainTok[:idx]
		for _, a := range strings.Split(attrPart, "@") {
			a = strings.ToLower(strings.TrimSpace(a))
			if a != "" {
				attrs = append(attrs, a)
			}
		}
	}
	for _, tok := range tokens[1:] {
		if strings.HasPrefix(tok, "@") && len(tok) > 1 {
			attrs = append(attrs, strings.ToLower(tok[1:]))
		} else if strings.HasPrefix(tok, "&") && len(tok) > 1 {
			affs = append(affs, strings.ToUpper(tok[1:]))
		}
	}

	dType := v2raygeo.Domain_Domain
	val := mainTok
	if idx := strings.Index(mainTok, ":"); idx != -1 {
		prefix := strings.ToLower(strings.TrimSpace(mainTok[:idx]))
		rest := strings.TrimSpace(mainTok[idx+1:])
		switch prefix {
		case "full":
			dType = v2raygeo.Domain_Full
			val = strings.ToLower(rest)
		case "domain":
			dType = v2raygeo.Domain_Domain
			val = strings.ToLower(rest)
		case "keyword":
			dType = v2raygeo.Domain_Plain
			val = strings.ToLower(rest)
		case "regexp":
			dType = v2raygeo.Domain_Regex
			val = rest
		default:
			return siteEntry{}, nil, fmt.Errorf("unknown rule type %q in %q", prefix, line)
		}
	} else {
		val = strings.ToLower(strings.TrimSpace(val))
	}

	return siteEntry{dType: dType, val: val, attrs: attrs}, affs, nil
}

func copyDirFiles(srcDir, dstDir string) (int, error) {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return 0, err
	}
	count := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(srcDir, e.Name()))
		if err != nil {
			return count, err
		}
		if err := os.WriteFile(filepath.Join(dstDir, e.Name()), b, 0o644); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

func extractCommunityTarball(dstDir string) (int, error) {
	tarGzData, err := fetchWithRetry(communityTarURL, 3)
	if err != nil {
		return 0, err
	}
	gzReader, err := gzip.NewReader(bytes.NewReader(tarGzData))
	if err != nil {
		return 0, err
	}
	defer gzReader.Close()
	tarReader := tar.NewReader(gzReader)
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return 0, err
	}
	count := 0
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return count, err
		}
		if strings.Contains(header.Name, "/data/") && !header.FileInfo().IsDir() {
			destPath := filepath.Join(dstDir, filepath.Base(header.Name))
			outFile, err := os.Create(destPath)
			if err != nil {
				return count, err
			}
			_, copyErr := io.Copy(outFile, tarReader)
			closeErr := outFile.Close()
			if copyErr != nil {
				return count, copyErr
			}
			if closeErr != nil {
				return count, closeErr
			}
			count++
		}
	}
	return count, nil
}

func validateGeoSites(sites []*v2raygeo.GeoSite) error {
	counts := make(map[string]int, len(sites))
	for _, s := range sites {
		counts[strings.ToUpper(s.CountryCode)] = len(s.Domain)
	}
	minRequired := map[string]int{
		"CN":               50000,
		"GEOLOCATION-!CN":  10000,
		"GEOLOCATION-CN":   3000,
		"GFW":              5000,
		"CATEGORY-ADS":     500,
		"CATEGORY-ADS-ALL": 500,
		"FAKEIP-FILTER":    100,
		"GOOGLE-CN":        50,
		"APPLE-CN":         50,
		"STEAM":            20,
		"TRACKER":          50,
		"HTTPDNS":          10,
	}
	for tag, minCount := range minRequired {
		if counts[tag] < minCount {
			return fmt.Errorf("sanity check failed: %s has %d entries (minimum required: %d)", tag, counts[tag], minCount)
		}
	}
	return nil
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func appendFileLines(path string, lines []string) error {
	if len(lines) == 0 {
		return nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString(strings.Join(lines, "\n") + "\n")
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

func main() {
	outputDir := flag.String("out", "./publish", "Output directory for compiled assets")
	communityDir := flag.String("community-dir", "", "Path to v2fly/domain-list-community/data directory")
	gfwlistPath := flag.String("gfwlist", "", "Path to temp-gfwlist.txt generated by gfwlist2dnsmasq")
	resDir := flag.String("res-dir", "./resouces", "Path to local rules resource directory")
	fakeipRulesetDir := flag.String("fakeip-ruleset-dir", "", "Output directory for standalone fakeip-filter.list and fakeip-filter.yaml")
	fakeipOnly := flag.Bool("fakeip-only", false, "Only generate standalone fakeip-filter ruleset files")
	emitDB := flag.Bool("emit-db", false, "Also emit sing-box geosite.db and geosite-lite.db")
	fromDat := flag.String("from-dat", "", "Path to existing geosite.dat to extract geosite-lite.dat from")
	liteOut := flag.String("lite-out", "", "Output file path for extracted geosite-lite.dat")
	flag.Parse()

	if *fakeipOnly {
		if *fakeipRulesetDir == "" {
			fatalf("-fakeip-ruleset-dir is required with -fakeip-only")
		}
		n, err := generateFakeIPRuleset(filepath.Join(*resDir, "fakeip-filter.txt"), *fakeipRulesetDir)
		if err != nil {
			fatalf("Failed to generate fakeip-filter ruleset: %v", err)
		}
		fmt.Printf("Generated standalone fakeip-filter ruleset (%d rules) in %s\n", n, *fakeipRulesetDir)
		return
	}

	if *fromDat != "" {
		raw, err := os.ReadFile(*fromDat)
		if err != nil {
			fatalf("Failed to read %s: %v", *fromDat, err)
		}
		fullList, err := v2raygeo.LoadSite(raw)
		if err != nil {
			fatalf("Failed to parse %s: %v", *fromDat, err)
		}
		var liteEntries []*v2raygeo.GeoSite
		for _, entry := range fullList {
			if liteBuiltinTags[strings.ToLower(entry.CountryCode)] {
				liteEntries = append(liteEntries, entry)
			}
		}
		protoLite, err := proto.Marshal(&v2raygeo.GeoSiteList{Entry: liteEntries})
		if err != nil {
			fatalf("Failed to marshal geosite-lite.dat: %v", err)
		}
		outPath := *liteOut
		if outPath == "" {
			outPath = filepath.Join(*outputDir, "geosite-lite.dat")
		}
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			fatalf("Failed to create directory for %s: %v", outPath, err)
		}
		if err := os.WriteFile(outPath, protoLite, 0o644); err != nil {
			fatalf("Failed to write %s: %v", outPath, err)
		}
		fmt.Printf("Extracted %d built-in categories into %s\n", len(liteEntries), outPath)
		return
	}

	startTime := time.Now()
	if err := os.MkdirAll(*outputDir, 0o755); err != nil {
		fatalf("Failed to create output directory: %v", err)
	}

	tempDir, err := os.MkdirTemp("", "geosite-build-*")
	if err != nil {
		fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tempDir)

	dataDir := filepath.Join(tempDir, "data")
	var communityCount int
	if *communityDir != "" {
		communityCount, err = copyDirFiles(*communityDir, dataDir)
	} else {
		communityCount, err = extractCommunityTarball(dataDir)
	}
	if err != nil {
		fatalf("Failed to prepare community data: %v", err)
	}
	fmt.Printf("Prepared %d community rule files\n", communityCount)

	fetched, err := fetchAll(map[string]string{
		"china":        chinaDomainsURL,
		"google":       googleDomainsURL,
		"apple":        appleDomainsURL,
		"customProxy":  customProxyURL,
		"winSpy":       winSpyURL,
		"winUpdate":    winUpdateURL,
		"winExtra":     winExtraURL,
		"steamCN":      steamCNURL,
		"biliIntl":     biliIntlURL,
		"oneDrive":     oneDriveURL,
		"sharePoint":   sharePointURL,
		"privateTrack": privateTrackURL,
		"xiu2Trackers": xiu2TrackersURL,
		"httpDNS":      httpDNSURL,
	}, 3)
	if err != nil {
		fatalf("%v", err)
	}
	chinaRaw := fetched["china"]
	googleRaw := fetched["google"]
	appleRaw := fetched["apple"]
	customProxyRaw := fetched["customProxy"]
	winSpyRaw := fetched["winSpy"]
	winUpdateRaw := fetched["winUpdate"]
	winExtraRaw := fetched["winExtra"]
	steamCNRaw := fetched["steamCN"]
	biliIntlRaw := fetched["biliIntl"]
	oneDriveRaw := fetched["oneDrive"]
	sharePointRaw := fetched["sharePoint"]
	privateTrackRaw := fetched["privateTrack"]
	xiu2TrackersRaw := fetched["xiu2Trackers"]
	httpDNSRaw := fetched["httpDNS"]

	directRemoveSet := loadRemovalSet(filepath.Join(*resDir, "direct-need-to-remove.txt"))
	proxyRemoveSet := loadRemovalSet(filepath.Join(*resDir, "proxy-need-to-remove.txt"))
	rejectRemoveSet := loadRemovalSet(filepath.Join(*resDir, "reject-need-to-remove.txt"))
	cnRemoveSet := loadRemovalSet(filepath.Join(*resDir, "cn-need-to-remove.txt"))
	tldCN := loadTLDSet(filepath.Join(*resDir, "tld-cn.txt"))
	tldNotCN := loadTLDSet(filepath.Join(*resDir, "tld-not-cn.txt"))
	directRoots := loadTLDSet(filepath.Join(*resDir, "direct.txt"))

	directRawLines := append(parseDnsmasqDomains(chinaRaw), loadPlainLines(filepath.Join(*resDir, "direct.txt"))...)
	directDedup := dedupPlainDomains(directRawLines)
	tempCN := filterRemoved(directDedup, directRemoveSet)

	var cnSorted []string
	seenCN := make(map[string]bool, len(tempCN))
	for _, d := range tempCN {
		if strings.Contains(d, "google") || strings.Contains(d, "manhua") || strings.Contains(d, "ooklaserver") || strings.Contains(d, "acg.rip") {
			continue
		}
		valid := extractValidDomain(d, 1, false)
		if valid != "" && !seenCN[valid] {
			seenCN[valid] = true
			cnSorted = append(cnSorted, valid)
		}
	}
	sort.Strings(cnSorted)
	cnBase := dedupCN(cnSorted, tldCN, tldNotCN, directRoots, directRemoveSet)

	var gfwDomains []string
	if *gfwlistPath != "" {
		b, err := os.ReadFile(*gfwlistPath)
		if err != nil {
			fatalf("Failed to read gfwlist %s: %v", *gfwlistPath, err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			if dom := extractValidDomain(line, 3, true); dom != "" {
				gfwDomains = append(gfwDomains, dom)
			}
		}
	} else {
		gfwRaw, err := fetchWithRetry("https://raw.githubusercontent.com/Loyalsoldier/v2ray-rules-dat/release/gfw.txt", 3)
		if err != nil {
			fatalf("%v", err)
		}
		for _, line := range strings.Split(string(gfwRaw), "\n") {
			if dom := extractValidDomain(line, 3, true); dom != "" {
				gfwDomains = append(gfwDomains, dom)
			}
		}
	}

	googleDomains := parseDnsmasqDomains(googleRaw)
	appleDomains := parseDnsmasqDomains(appleRaw)
	customProxyDomains, proxyReserve := parseCustomProxy(customProxyRaw)
	localProxyLines := loadPlainLines(filepath.Join(*resDir, "proxy.txt"))

	proxyRawLines := make([]string, 0, len(gfwDomains)+len(googleDomains)+len(customProxyDomains)+len(localProxyLines))
	proxyRawLines = append(proxyRawLines, gfwDomains...)
	proxyRawLines = append(proxyRawLines, googleDomains...)
	proxyRawLines = append(proxyRawLines, customProxyDomains...)
	proxyRawLines = append(proxyRawLines, localProxyLines...)
	proxyDedup := dedupPlainDomains(proxyRawLines)
	tempProxy := filterRemoved(proxyDedup, proxyRemoveSet)
	proxyReserve = filterRemoved(proxyReserve, proxyRemoveSet)

	var proxySorted []string
	seenProxy := make(map[string]bool, len(tempProxy))
	for _, d := range tempProxy {
		valid := extractValidDomain(d, 1, false)
		if valid != "" && !seenProxy[valid] {
			seenProxy[valid] = true
			proxySorted = append(proxySorted, valid)
		}
	}
	sort.Strings(proxySorted)
	proxyFinal := dedupProxy(proxySorted, proxyReserve, tldNotCN, tldCN, proxyRemoveSet, cnBase)
	proxyFinal = append(proxyFinal, "ipleak.net", "browserleaks.org")

	geoCNLines := loadPlainLines(filepath.Join(*resDir, "geolocation-cn.txt"))
	if err := appendFileLines(filepath.Join(dataDir, "geolocation-cn"), geoCNLines); err != nil {
		fatalf("Failed to append geolocation-cn: %v", err)
	}
	for _, cat := range []string{"geolocation-cn", "huaweicloud", "wangsu", "alibabacloud", "aliyun"} {
		if err := removeFromFile(filepath.Join(dataDir, cat), cnRemoveSet); err != nil {
			fatalf("Failed to clean %s: %v", cat, err)
		}
	}

	if tagged, err := tagNotCNDirectory(dataDir, filepath.Join(*resDir, "not-cn.txt")); err != nil {
		fatalf("Failed to tag @!cn: %v", err)
	} else {
		fmt.Printf("Tagged %d rules with @!cn\n", tagged)
	}

	cnFinal := append(append([]string(nil), cnBase...), geoCNLines...)
	if err := os.WriteFile(filepath.Join(dataDir, "cn"), []byte(strings.Join(cnFinal, "\n")+"\n"), 0o644); err != nil {
		fatalf("Failed to write cn: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "geolocation-!cn"), []byte(strings.Join(proxyFinal, "\n")+"\n"), 0o644); err != nil {
		fatalf("Failed to write geolocation-!cn: %v", err)
	}

	rejectDedup := dedupPlainDomains(loadPlainLines(filepath.Join(*resDir, "reject.txt")))
	tempReject := filterRemoved(rejectDedup, rejectRemoveSet)
	if err := appendFileLines(filepath.Join(dataDir, "category-ads"), tempReject); err != nil {
		fatalf("Failed to append category-ads: %v", err)
	}
	if err := cleanAdsDirectory(dataDir, rejectRemoveSet); err != nil {
		fatalf("Failed to clean ads directory: %v", err)
	}

	gcnFull := make([]string, 0, len(googleDomains))
	for _, d := range googleDomains {
		gcnFull = append(gcnFull, "full:"+d)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "google-cn"), []byte(strings.Join(gcnFull, "\n")+"\n"), 0o644); err != nil {
		fatalf("Failed to write google-cn: %v", err)
	}
	acnFull := make([]string, 0, len(appleDomains))
	for _, d := range appleDomains {
		acnFull = append(acnFull, "full:"+d)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "apple-cn"), []byte(strings.Join(acnFull, "\n")+"\n"), 0o644); err != nil {
		fatalf("Failed to write apple-cn: %v", err)
	}

	gfwRawCombined := make([]string, 0, len(gfwDomains)+len(localProxyLines))
	gfwRawCombined = append(gfwRawCombined, gfwDomains...)
	for _, line := range localProxyLines {
		if dom := extractValidDomain(line, 3, true); dom != "" {
			gfwRawCombined = append(gfwRawCombined, dom)
		}
	}
	gfwFinal := filterRemoved(dedupPlainDomains(gfwRawCombined), proxyRemoveSet)
	if err := os.WriteFile(filepath.Join(dataDir, "gfw"), []byte(strings.Join(gfwFinal, "\n")+"\n"), 0o644); err != nil {
		fatalf("Failed to write gfw: %v", err)
	}

	for name, raw := range map[string][]byte{
		"win-spy":    winSpyRaw,
		"win-update": winUpdateRaw,
		"win-extra":  winExtraRaw,
	} {
		hosts := parseHosts0000(raw)
		if err := os.WriteFile(filepath.Join(dataDir, name), []byte(strings.Join(hosts, "\n")+"\n"), 0o644); err != nil {
			fatalf("Failed to write %s: %v", name, err)
		}
	}

	if err := mergeSteamCN(filepath.Join(dataDir, "steam"), parseSteamCNLines(steamCNRaw)); err != nil {
		fatalf("Failed to merge SteamCN: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dataDir, "biliintl"), biliIntlRaw, 0o644); err != nil {
		fatalf("Failed to write biliintl: %v", err)
	}
	oneDriveRules := append(parseClashLines(oneDriveRaw), "sharepoint.cn")
	if err := os.WriteFile(filepath.Join(dataDir, "onedrive"), []byte(strings.Join(oneDriveRules, "\n")+"\n"), 0o644); err != nil {
		fatalf("Failed to write onedrive: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "sharepoint"), sharePointRaw, 0o644); err != nil {
		fatalf("Failed to write sharepoint: %v", err)
	}
	trackerRules := append(parseClashLines(privateTrackRaw), parseXIU2Trackers(xiu2TrackersRaw)...)
	if err := os.WriteFile(filepath.Join(dataDir, "tracker"), []byte(strings.Join(trackerRules, "\n")+"\n"), 0o644); err != nil {
		fatalf("Failed to write tracker: %v", err)
	}
	httpDNSRules := parseClashLines(httpDNSRaw)
	if err := os.WriteFile(filepath.Join(dataDir, "httpdns"), []byte(strings.Join(httpDNSRules, "\n")+"\n"), 0o644); err != nil {
		fatalf("Failed to write httpdns: %v", err)
	}
	if err := appendFileLines(filepath.Join(dataDir, "category-dev"), []string{"zed.dev"}); err != nil {
		fatalf("Failed to append category-dev: %v", err)
	}

	fakeIPPath := filepath.Join(*resDir, "fakeip-filter.txt")
	fakeIPRaw, err := os.ReadFile(fakeIPPath)
	if err != nil {
		fatalf("Failed to read %s: %v", fakeIPPath, err)
	}
	fakeIPGeoSite := formatFakeIPForGeoSite(fakeIPRaw)
	if err := os.WriteFile(filepath.Join(dataDir, "fakeip-filter"), []byte(strings.Join(fakeIPGeoSite, "\n")+"\n"), 0o644); err != nil {
		fatalf("Failed to write fakeip-filter: %v", err)
	}
	if *fakeipRulesetDir != "" {
		n, err := generateFakeIPRuleset(fakeIPPath, *fakeipRulesetDir)
		if err != nil {
			fatalf("Failed to generate fakeip-filter ruleset: %v", err)
		}
		fmt.Printf("Generated standalone fakeip-filter ruleset (%d rules)\n", n)
	}

	siteListFull, err := compileDataDir(dataDir)
	if err != nil {
		fatalf("Failed to compile geosite data: %v", err)
	}
	if err := validateGeoSites(siteListFull); err != nil {
		fatalf("%v", err)
	}

	protoDataFull, err := proto.Marshal(&v2raygeo.GeoSiteList{Entry: siteListFull})
	if err != nil {
		fatalf("Failed to marshal geosite.dat: %v", err)
	}
	if err := os.WriteFile(filepath.Join(*outputDir, "geosite.dat"), protoDataFull, 0o644); err != nil {
		fatalf("Failed to write geosite.dat: %v", err)
	}

	var siteListLite []*v2raygeo.GeoSite
	for _, entry := range siteListFull {
		if liteBuiltinTags[strings.ToLower(entry.CountryCode)] {
			siteListLite = append(siteListLite, entry)
		}
	}
	if len(siteListLite) != len(liteBuiltinTags) {
		fatalf("geosite-lite.dat expected %d categories, got %d", len(liteBuiltinTags), len(siteListLite))
	}
	protoDataLite, err := proto.Marshal(&v2raygeo.GeoSiteList{Entry: siteListLite})
	if err != nil {
		fatalf("Failed to marshal geosite-lite.dat: %v", err)
	}
	if err := os.WriteFile(filepath.Join(*outputDir, "geosite-lite.dat"), protoDataLite, 0o644); err != nil {
		fatalf("Failed to write geosite-lite.dat: %v", err)
	}

	if *emitDB {
		for _, pair := range []struct {
			path  string
			sites []*v2raygeo.GeoSite
		}{
			{filepath.Join(*outputDir, "geosite.db"), siteListFull},
			{filepath.Join(*outputDir, "geosite-lite.db"), siteListLite},
		} {
			f, err := os.Create(pair.path)
			if err != nil {
				fatalf("Failed to create %s: %v", pair.path, err)
			}
			if err := convert.V2RaySiteToSing(pair.sites, f); err != nil {
				f.Close()
				fatalf("Failed to write %s: %v", pair.path, err)
			}
			if err := f.Close(); err != nil {
				fatalf("Failed to close %s: %v", pair.path, err)
			}
		}
	}

	fmt.Printf("Built geosite.dat (%d categories) and geosite-lite.dat (%d categories) in %v\n",
		len(siteListFull), len(siteListLite), time.Since(startTime))
}
