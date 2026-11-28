// Diagnotic helper for the Avito search logic. Does NOT modify the parser.
//
//   go run ./tools/search_audit             # offline checks (regex, dates, prices, config)
//   go run ./tools/search_audit -live       # open the feed in Chrome and dump real DOM values
//   go run ./tools/search_audit -live -dump # additionally save feed HTML to search_audit_dump.html
//
// Run from the repository root so config.json is found.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
)

const baseSite = "https://www.avito.ru"

type searchTarget struct {
	Query    string `json:"query"`
	MaxPrice int    `json:"max_price"`
}

type cfgFile struct {
	City      string         `json:"city"`
	CitySlug  string         `json:"city_slug"`
	Cities    []struct {
		Path string `json:"path"`
		Slug string `json:"slug"`
	} `json:"cities"`
	MinPrice  int            `json:"min_price"`
	StopWords []string       `json:"stop_words"`
	Targets   []searchTarget `json:"targets"`
}

// ---- exact copies of the CURRENT parser logic (for comparison) ----

func matchTargetOld(text string, targets []searchTarget) (searchTarget, bool) {
	lowerText := strings.ToLower(text)
	var best searchTarget
	matched := false
	for _, t := range targets {
		q := strings.ToLower(strings.TrimSpace(t.Query))
		if q == "" {
			continue
		}
		parts := strings.Fields(q)
		for i, p := range parts {
			parts[i] = regexp.QuoteMeta(p)
		}
		pattern := `\b` + strings.Join(parts, `\s*`) + `\b`
		re, err := regexp.Compile(pattern)
		if err == nil && re.MatchString(lowerText) && (!matched || len(q) > len(best.Query)) {
			best, matched = t, true
		}
	}
	return best, matched
}

func isPostedTodayOld(dateText string) bool {
	lower := strings.ToLower(dateText)
	return strings.Contains(lower, "сегодня") ||
		strings.Contains(lower, "минут") ||
		strings.Contains(lower, "час") ||
		strings.Contains(lower, "только что")
}

// ---- proposed replacements (what the checks expect) ----

func normalizeForMatch(s string) string {
	s = strings.ToLower(s)
	replacer := strings.NewReplacer("ё", "е", "-", " ", "/", " ", ".", " ", ",", " ", "_", " ", "(", " ", ")", " ")
	s = replacer.Replace(s)
	// "RTX4060" and "rtx4060ti" -> "rtx 4060", "rtx 4060 ti"
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		if i > 0 {
			prev := runes[i-1]
			letterToDigit := unicode.IsLetter(prev) && unicode.IsDigit(r)
			digitToLetter := unicode.IsDigit(prev) && unicode.IsLetter(r)
			if letterToDigit || digitToLetter {
				b.WriteRune(' ')
			}
		}
		b.WriteRune(r)
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func matchTargetProposed(text string, targets []searchTarget) (searchTarget, bool) {
	norm := normalizeForMatch(text)
	var best searchTarget
	var bestLen int
	matched := false
	for _, t := range targets {
		q := normalizeForMatch(t.Query)
		if q == "" {
			continue
		}
		parts := strings.Fields(q)
		pattern := strings.Join(parts, `\s+`)
		re, err := regexp.Compile(pattern)
		if err == nil && re.MatchString(norm) && (!matched || len(q) > bestLen) {
			best, bestLen, matched = t, len(q), true
		}
	}
	return best, matched
}

// Mirrors the fixed logic in main.go: calendar day in Saratov (UTC+4).
var saratovLoc = time.FixedZone("SARATOV", 4*60*60)

var (
	reMinutesAgo = regexp.MustCompile(`(\d+)\s*минут`)
	reHoursAgo   = regexp.MustCompile(`(\d+)\s*час`)
	reDaysAgo    = regexp.MustCompile(`(\d+)\s*дн(?:ень|я|ей)`)
	reTimeOfDay  = regexp.MustCompile(`(\d{1,2}):(\d{2})`)
)

func isPostedTodayProposed(dateText string) bool {
	s := strings.ToLower(strings.TrimSpace(dateText))
	if s == "" {
		return false
	}
	now := time.Now().In(saratovLoc)
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, saratovLoc)
	var posted time.Time
	switch {
	case strings.Contains(s, "только что"):
		posted = now
	case strings.Contains(s, "сегодня"):
		posted = todayStart
		if m := reTimeOfDay.FindStringSubmatch(s); m != nil {
			h, _ := strconv.Atoi(m[1])
			min, _ := strconv.Atoi(m[2])
			posted = time.Date(now.Year(), now.Month(), now.Day(), h, min, 0, 0, saratovLoc)
		}
	case strings.Contains(s, "час"):
		if m := reHoursAgo.FindStringSubmatch(s); m != nil {
			n, _ := strconv.Atoi(m[1])
			posted = now.Add(-time.Duration(n) * time.Hour)
		}
	case strings.Contains(s, "минут"):
		if m := reMinutesAgo.FindStringSubmatch(s); m != nil {
			n, _ := strconv.Atoi(m[1])
			posted = now.Add(-time.Duration(n) * time.Minute)
		}
	case strings.Contains(s, "дн"):
		if m := reDaysAgo.FindStringSubmatch(s); m != nil {
			n, _ := strconv.Atoi(m[1])
			posted = now.AddDate(0, 0, -n)
		}
	case strings.Contains(s, "вчера"):
		posted = todayStart.AddDate(0, 0, -1)
		if m := reTimeOfDay.FindStringSubmatch(s); m != nil {
			h, _ := strconv.Atoi(m[1])
			min, _ := strconv.Atoi(m[2])
			posted = time.Date(now.Year(), now.Month(), now.Day()-1, h, min, 0, 0, saratovLoc)
		}
	default:
		return false
	}
	return !posted.Before(todayStart) && !posted.After(now)
}

func parsePriceProposed(raw string) (int, bool) {
	if raw == "" {
		return 0, false
	}
	clean := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\u00a0' || r == '\u202f' || r == '\t' {
			return -1
		}
		return r
	}, raw)
	clean = strings.TrimSuffix(strings.TrimSuffix(clean, ",00"), ".00")
	n, err := strconv.Atoi(clean)
	return n, err == nil
}

func loadCfg(path string) cfgFile {
	var c cfgFile
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Println("config read error:", err)
		return c
	}
	if err := json.Unmarshal(b, &c); err != nil {
		fmt.Println("config parse error:", err)
	}
	return c
}

type check struct {
	name string
	got  string
	want string
	ok   bool
}

func runOffline(cfg cfgFile) {
	var checks []check

	type matchCase struct {
		query string
		title string
		want  bool
	}
	matchCases := []matchCase{
		{"rx 6600 xt", "RX 6600 XT 8GB", true},
		{"rx 6600 xt", "RX-6600 XT 8GB", true},
		{"rtx 3060 ti", "GeForce RTX 3060-Ti 8GB", true},
		{"rx 6600", "RX/6600 8Gb", true},
		{"rtx 4060", "RTX4060 8GB", true},
		{"rtx 4060", "Куплю rtx 4060", true}, // stop-word should handle this, not the matcher
	}
	for _, tc := range matchCases {
		_, oldOK := matchTargetOld(tc.title, []searchTarget{{Query: tc.query}})
		_, newOK := matchTargetProposed(tc.title, []searchTarget{{Query: tc.query}})
		checks = append(checks, check{
			name: fmt.Sprintf("match %-12s in %q", tc.query, tc.title),
			got:  fmt.Sprintf("before=%v fixed=%v", oldOK, newOK),
			want: fmt.Sprintf("%v", tc.want),
			ok:   newOK == tc.want,
		})
	}

	type dateCase struct {
		text string
		want bool
	}
	dateCases := []dateCase{
		{"только что", true},
		{"5 минут назад", true},
		{"2 часа назад", true},
		{"Сегодня в 14:20", true},
		{"24 часа назад", false},
		{"48 часов назад", false},
		{"Вчера в 23:59", false},
	}
	for _, tc := range dateCases {
		oldOK := isPostedTodayOld(tc.text)
		newOK := isPostedTodayProposed(tc.text)
		checks = append(checks, check{
			name: fmt.Sprintf("date %q", tc.text),
			got:  fmt.Sprintf("before=%v fixed=%v", oldOK, newOK),
			want: fmt.Sprintf("%v", tc.want),
			ok:   newOK == tc.want,
		})
	}

	for _, raw := range []string{"17500", "17 500", "17\u00a0500", "1 050,00"} {
		oldN, _ := strconv.Atoi(raw)
		newN, newOK := parsePriceProposed(raw)
		wantN := oldN
		if strings.Contains(raw, " ") || strings.Contains(raw, "\u00a0") {
			wantN = 17500
			if strings.HasPrefix(raw, "1 ") {
				wantN = 1050
			}
		}
		checks = append(checks, check{
			name: fmt.Sprintf("price %q", raw),
			got:  fmt.Sprintf("before=%d fixed=%d/%v", oldN, newN, newOK),
			want: fmt.Sprintf("%d", wantN),
			ok:   newN == wantN && newOK,
		})
	}

	fmt.Println("=== OFFLINE CHECKS (before = snapshot of the old code, fixed = current main.go logic) ===")
	fails := 0
	for _, c := range checks {
		mark := "OK  "
		if !c.ok {
			mark = "FAIL"
			fails++
		}
		fmt.Printf("[%s] %-52s got: %-32s want: %s\n", mark, c.name, c.got, c.want)
	}
	fmt.Printf("offline: %d/%d passed\n\n", len(checks)-fails, len(checks))

	fmt.Println("=== CONFIG CHECKS ===")
	seen := map[string][]int{}
	for i, t := range cfg.Targets {
		seen[strings.ToLower(strings.TrimSpace(t.Query))] = append(seen[strings.ToLower(strings.TrimSpace(t.Query))], i+1)
	}
	for q, lines := range seen {
		if len(lines) > 1 {
			fmt.Printf("[WARN] duplicate target %q (lines %v in JSON): only the first one wins in matchTarget\n", q, lines)
		}
	}
	for _, t := range cfg.Targets {
		if strings.TrimSpace(t.Query) == "" {
			fmt.Println("[WARN] empty target query")
		}
		if t.MaxPrice > 0 && t.MaxPrice < cfg.MinPrice {
			fmt.Printf("[WARN] target %q max_price=%d < min_price=%d: it can never match\n", t.Query, t.MaxPrice, cfg.MinPrice)
		}
	}
	if len(cfg.Cities) > 0 {
		for i, c := range cfg.Cities {
			if c.Slug == "" {
				fmt.Printf("[WARN] cities[%d] has empty slug: no city filter for that feed\n", i)
			}
		}
	} else if cfg.CitySlug == "" {
		if strings.HasPrefix(cfg.City, "rossiya") {
			fmt.Println("[INFO] all-Russia mode: empty city_slug is intentional, no city filter applied")
		} else {
			fmt.Println("[WARN] city_slug is empty: NO city filter at all (cross-region/delivery ads will pass)")
		}
	}
	fmt.Printf("targets: %d, min_price: %d, city: %s, cities: %d\n\n", len(cfg.Targets), cfg.MinPrice, cfg.City, len(cfg.Cities))
}

func runLive(cfg cfgFile, dump bool) {
	u := launcher.New().Leakless(false).Headless(false).NoSandbox(true).MustLaunch()
	browser := rod.New().ControlURL(u).MustConnect()
	defer browser.MustClose()

	page := browser.MustPage("")
	feedURL := fmt.Sprintf("%s/%s?s=104&localPriority=1", baseSite, cfg.City)
	fmt.Printf("opening %s\n", feedURL)
	page.MustNavigate(feedURL)
	time.Sleep(9 * time.Second)

	html, err := page.HTML()
	if err != nil {
		fmt.Println("HTML error:", err)
		return
	}
	lower := strings.ToLower(html)
	for _, marker := range []string{"доступ ограничен", "проблема с ip", "капча", "captcha"} {
		if strings.Contains(lower, marker) {
			fmt.Printf("[WARN] possible anti-bot page: %q\n", marker)
		}
	}
	if dump {
		if err := os.WriteFile("search_audit_dump.html", []byte(html), 0644); err != nil {
			fmt.Println("dump error:", err)
		} else {
			fmt.Println("saved search_audit_dump.html")
		}
	}

	for _, sel := range []string{
		`[data-marker="item"]`,
		`[data-marker="item-date"]`,
		`[itemprop="name"]`,
		`[itemprop="price"]`,
		`[itemprop="description"]`,
		`a[itemprop="url"]`,
		`[data-marker="search-form/submit-button"]`,
	} {
		els, err := page.Elements(sel)
		if err != nil {
			fmt.Printf("%-45s ERROR %v\n", sel, err)
			continue
		}
		fmt.Printf("%-45s %d\n", sel, len(els))
	}

	items, err := page.Elements(`[data-marker="item"]`)
	if err != nil {
		fmt.Println("no items:", err)
		return
	}
	dates := map[string]int{}
	prefixes := map[string]int{}
	for i, el := range items {
		id := ""
		if p, err := el.Attribute("data-item-id"); err == nil && p != nil {
			id = *p
		}
		date := ""
		if de, err := el.Element(`[data-marker="item-date"]`); err == nil {
			date, _ = de.Text()
		}
		dates[date]++
		href := ""
		if le, err := el.Element(`a[itemprop="url"]`); err == nil {
			if hp, err := le.Attribute("href"); err == nil && hp != nil {
				href = *hp
			}
		}
		seg := href
		if j := strings.Index(href[1:], "/"); j > 0 {
			seg = href[:j+1]
		}
		prefixes[seg]++
		priceAttr := ""
		if pe, err := el.Element(`[itemprop="price"]`); err == nil {
			if pa, err := pe.Attribute("content"); err == nil && pa != nil {
				priceAttr = *pa
			}
		}
		if i < 12 {
			var title string
			if ne, err := el.Element(`[itemprop="name"]`); err == nil {
				title, _ = ne.Text()
			}
			fmt.Printf("item %2d id=%-12s date=%-24q price=%-14q href=%q\n     title=%q\n", i, id, date, priceAttr, href, title)
		}
	}

	fmt.Println("\ndate values on page:")
	keys := make([]string, 0, len(dates))
	for k := range dates {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("  %-28q x%d  old_is_today=%v proposed=%v\n", k, dates[k], isPostedTodayOld(k), isPostedTodayProposed(k))
	}
	fmt.Println("href prefixes:", prefixes)
}

func main() {
	cfgPath := flag.String("config", "config.json", "path to config.json")
	live := flag.Bool("live", false, "open a real browser and inspect the live feed")
	dump := flag.Bool("dump", false, "save page HTML to search_audit_dump.html (only with -live)")
	flag.Parse()

	cfg := loadCfg(*cfgPath)
	runOffline(cfg)
	if *live {
		runLive(cfg, *dump)
	}
}
