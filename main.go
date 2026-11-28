package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/gofiber/fiber/v3"
	_ "modernc.org/sqlite"
)

const (
	BASE_SITE        = "https://www.avito.ru"
	maxItemsPerPage  = 50
	maxDealsPerCycle = 10
	blockStateFile   = "block_state.json"
)

type SearchTarget struct {
	Query    string `json:"query"`
	MaxPrice int    `json:"max_price"`
}

type Config struct {
	TgToken             string         `json:"tg_token"`
	TgChatID            int64          `json:"tg_chat_id"`
	TgProxy             string         `json:"tg_proxy"`
	TgApiURL            string         `json:"tg_api_url"`
	City                string         `json:"city"`
	CitySlug            string         `json:"city_slug"`
	MinPrice            int            `json:"min_price"`
	CycleWaitMinSec     int            `json:"cycle_wait_min_sec"`
	CycleWaitMaxSec     int            `json:"cycle_wait_max_sec"`
	OnlyPrivate         *bool          `json:"only_private"`
	StopWords           []string       `json:"stop_words"`
	Targets             []SearchTarget `json:"targets"`
	BlockCooldownMinSec int            `json:"block_cooldown_min_sec"`
	BlockCooldownMaxSec int            `json:"block_cooldown_max_sec"`
}

type AdResponse struct {
	Found bool   `json:"found"`
	ID    string `json:"id"`
	Price int    `json:"price"`
	Title string `json:"title"`
}

type DealRecord struct {
	ID        int    `json:"id"`
	ListingID string `json:"listing_id"`
	Title     string `json:"title"`
	Model     string `json:"model"`
	Price     int    `json:"price"`
	MaxPrice  int    `json:"max_price"`
	Savings   int    `json:"savings"`
	URL       string `json:"url"`
	FoundAt   string `json:"found_at"`
}

type dealCandidate struct {
	ad       AdResponse
	rawTitle string
	model    string
	maxPrice int
	savings  int
	discount float64
	url      string
	el       *rod.Element
}

var (
	latestAd     AdResponse
	adGeneration uint64
	mu           sync.RWMutex
	db           *sql.DB

	blockedUntil time.Time
	blockCount   int
	cleanCycles  int
)

type persistedBlockState struct {
	BlockedUntilUnix int64 `json:"blocked_until_unix"`
	BlockCount       int   `json:"block_count"`
	CleanCycles      int   `json:"clean_cycles"`
}

func sleepWithCountdown(d time.Duration, label string) {
	end := time.Now().Add(d)
	for {
		left := time.Until(end)
		if left <= 0 {
			return
		}
		fmt.Printf("%s: %s left...\n", label, left.Round(time.Second))
		step := 120 * time.Second
		if left < step {
			step = left
		}
		time.Sleep(step)
	}
}

func loadBlockState() {
	data, err := os.ReadFile(blockStateFile)
	if err != nil {
		return
	}
	var s persistedBlockState
	if err := json.Unmarshal(data, &s); err != nil {
		return
	}
	blockedUntil = time.Unix(s.BlockedUntilUnix, 0)
	blockCount = s.BlockCount
	cleanCycles = s.CleanCycles
	if wait := time.Until(blockedUntil); wait > 0 {
		fmt.Printf("Restored IP block state: %s left, block #%d\n", wait.Round(time.Second), blockCount)
	}
}

func saveBlockState() {
	s := persistedBlockState{
		BlockedUntilUnix: blockedUntil.Unix(),
		BlockCount:       blockCount,
		CleanCycles:      cleanCycles,
	}
	data, err := json.Marshal(s)
	if err == nil {
		_ = os.WriteFile(blockStateFile, data, 0644)
	}
}

func initDB() {
	var err error
	db, err = sql.Open("sqlite", "deals.db")
	if err != nil {
		fmt.Println("Failed to open SQLite database:", err)
		return
	}

	_, _ = db.Exec("PRAGMA busy_timeout = 2000")

	schema := `
    CREATE TABLE IF NOT EXISTS deals (
        id INTEGER PRIMARY KEY AUTOINCREMENT,
        listing_id TEXT UNIQUE,
        title TEXT,
        model TEXT,
        price INTEGER,
        max_price INTEGER,
        savings INTEGER,
        url TEXT,
        found_at DATETIME DEFAULT CURRENT_TIMESTAMP
    );`
	if _, err := db.Exec(schema); err != nil {
		fmt.Println("Failed to initialize SQLite schema:", err)
	}
}

func saveDealToDB(listingID, title, model string, price, maxPrice, savings int, adURL string) {
	if db == nil {
		return
	}
	_, err := db.Exec(
		`INSERT OR IGNORE INTO deals (listing_id, title, model, price, max_price, savings, url, found_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		listingID, title, model, price, maxPrice, savings, adURL, time.Now().Format("2006-01-02 15:04:05"),
	)
	if err != nil {
		fmt.Println("SQLite insert error:", err)
	}
}

func main() {
	if exePath, err := os.Executable(); err == nil {
		_ = os.Chdir(filepath.Dir(exePath))
	}

	initDB()
	if db != nil {
		defer db.Close()
	}

	go startUDPDiscovery()
	go startPrivateTelegramBot()
	go startParserLoop()

	app := fiber.New()

	app.Get("/rx6600", func(c fiber.Ctx) error {
		mu.RLock()
		defer mu.RUnlock()
		return c.JSON(latestAd)
	})

	app.Get("/deals", func(c fiber.Ctx) error {
		if db == nil {
			return c.Status(500).SendString("Database not initialized")
		}
		rows, err := db.Query("SELECT id, listing_id, title, model, price, max_price, savings, url, found_at FROM deals ORDER BY savings DESC, id DESC LIMIT 100")
		if err != nil {
			return c.Status(500).SendString(err.Error())
		}
		defer rows.Close()

		var records []DealRecord
		for rows.Next() {
			var r DealRecord
			if err := rows.Scan(&r.ID, &r.ListingID, &r.Title, &r.Model, &r.Price, &r.MaxPrice, &r.Savings, &r.URL, &r.FoundAt); err == nil {
				records = append(records, r)
			}
		}
		return c.JSON(records)
	})

	app.Get("/ignore", func(c fiber.Ctx) error {
		id := c.Query("id")
		if id == "" {
			return c.Status(400).SendString("Specify ?id=...")
		}
		f, err := os.OpenFile("ignore.txt", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err == nil {
			defer f.Close()
			f.WriteString("\n" + id)
		}

		mu.Lock()
		adGeneration++
		if latestAd.ID == id {
			latestAd = AdResponse{Found: false}
		}
		mu.Unlock()

		return c.SendString("ID " + id + " added to ignore.txt")
	})

	fmt.Println("Server started on port 8080 (SQLite + Private Telegram + Auto-Clean enabled)...")
	if err := app.Listen(":8080"); err != nil {
		fmt.Println("FATAL: cannot listen on :8080 (another instance may still be running):", err)
		os.Exit(1)
	}
}
func cleanDiskCache(page *rod.Page) {
	// The persistent Chrome profile (cookies, cache, session) is intentionally kept:
	// wiping it on every start looks like a fresh bot and drops the Avito session.
	if page != nil {
		_, _ = page.Eval(`() => { if (window.caches) { caches.keys().then(ks => ks.forEach(k => caches.delete(k))); } }`)
	}

	if db != nil {
		_, _ = db.Exec("DELETE FROM deals WHERE found_at < datetime('now', '-14 days')")
	}
	fmt.Println("Runtime cache and old deals cleaned (browser profile kept).")
}

func isIPBlockHTML(html string) bool {
	lower := strings.ToLower(html)
	return strings.Contains(lower, "доступ ограничен") || strings.Contains(lower, "проблема с ip")
}

func handleIPBlock(cfg Config) {
	blockCount++
	cleanCycles = 0

	minSec := cfg.BlockCooldownMinSec
	if minSec <= 0 {
		minSec = 600
	}
	if minSec > 7200 {
		minSec = 7200
	}
	maxSec := cfg.BlockCooldownMaxSec
	if maxSec < minSec {
		maxSec = minSec
	}
	if maxSec > 7200 {
		maxSec = 7200
	}

	shift := blockCount - 1
	if shift > 3 {
		shift = 3
	}
	waitSec := (minSec + rand.Intn(maxSec-minSec+1)) * (1 << uint(shift))
	if waitSec > 7200 {
		waitSec = 7200
	}

	blockedUntil = time.Now().Add(time.Duration(waitSec) * time.Second)
	saveBlockState()
	fmt.Printf("WARNING: Avito IP block detected (block #%d). No reload attempts, pausing %s...\n",
		blockCount, time.Duration(waitSec)*time.Second)
	sendTelegramText(cfg, fmt.Sprintf("⚠️ Avito IP block detected. Pausing %d min before the next scan.", waitSec/60), false)
	sleepWithCountdown(time.Duration(waitSec)*time.Second, "IP block pause")
}

func killOldParserChrome() error {
	fmt.Println("Cleaning up lingering parser browser processes...")
	script := `Get-CimInstance Win32_Process -Filter "Name = 'chrome.exe'" | Where-Object { $_.CommandLine -match 'avito-profile|chrome-profile' } | ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }; Start-Sleep -Milliseconds 800; @(Get-CimInstance Win32_Process -Filter "Name = 'chrome.exe'" | Where-Object { $_.CommandLine -match 'avito-profile|chrome-profile' }).Count`
	cmd := exec.Command("powershell", "-NoProfile", "-Command", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to stop old parser Chrome: %v: %s", err, strings.TrimSpace(string(out)))
	}
	left := strings.TrimSpace(string(out))
	if left != "" && left != "0" {
		return fmt.Errorf("%s Chrome process(es) still hold the parser profile", left)
	}
	return nil
}

func prepareBrowserProfile() error {
	if err := killOldParserChrome(); err != nil {
		return err
	}
	// A stale DevToolsActivePort makes Rod connect to a dead debug port.
	for _, dir := range []string{"avito-profile", "chrome-profile"} {
		for _, name := range []string{"SingletonLock", "SingletonCookie", "SingletonSocket", "DevToolsActivePort"} {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
	return nil
}

func buildFilteredFeedURL(cfg Config) string {
	u := fmt.Sprintf("%s/%s?s=104&localPriority=1", BASE_SITE, cfg.City)
	if cfg.MinPrice > 0 {
		u += fmt.Sprintf("&pmin=%d", cfg.MinPrice)
	}
	highestMax := 0
	for _, t := range cfg.Targets {
		if t.MaxPrice > highestMax {
			highestMax = t.MaxPrice
		}
	}
	if highestMax > 0 {
		u += fmt.Sprintf("&pmax=%d", highestMax)
	}
	if cfg.OnlyPrivate == nil || *cfg.OnlyPrivate {
		u += "&user=1"
	}
	return u
}

func loadConfig() Config {
	cfg := Config{
		City:                "moskva/tovary_dlya_kompyutera/komplektuyuschie/videokarty-ASgBAgICAkTGB~pm7gmmZw",
		CitySlug:            "/moskva/",
		MinPrice:            12000,
		CycleWaitMinSec:     90,
		CycleWaitMaxSec:     180,
		BlockCooldownMinSec: 600,
		BlockCooldownMaxSec: 1800,
		StopWords:           []string{"нерабоч", "на запчасти", "артефакт", "коробка", "куплю"},
		Targets: []SearchTarget{
			{Query: "rx 6600 xt", MaxPrice: 17500},
			{Query: "rtx 4060", MaxPrice: 24500},
		},
	}
	data, err := os.ReadFile("config.json")
	if err == nil {
		json.Unmarshal(data, &cfg)
	}
	return cfg
}

func getTelegramBaseURL(cfg Config) string {
	if cfg.TgApiURL != "" {
		return strings.TrimRight(cfg.TgApiURL, "/")
	}
	return "https://api.telegram.org"
}

func getTelegramClient(cfg Config, timeout time.Duration) *http.Client {
	transport := &http.Transport{}
	if cfg.TgProxy != "" {
		if proxyURL, err := url.Parse(cfg.TgProxy); err == nil {
			transport.Proxy = http.ProxyURL(proxyURL)
		}
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}
}

func sendTelegramText(cfg Config, text string, preview bool) {
	if cfg.TgToken == "" || cfg.TgChatID == 0 {
		return
	}
	client := getTelegramClient(cfg, 10*time.Second)
	apiURL := getTelegramBaseURL(cfg) + "/bot" + cfg.TgToken + "/sendMessage"
	body := fmt.Sprintf(`{"chat_id":%d,"text":%q,"disable_web_page_preview":%v}`, cfg.TgChatID, text, !preview)
	resp, err := client.Post(apiURL, "application/json", strings.NewReader(body))
	if err != nil {
		fmt.Println("Telegram send error:", err)
		return
	}
	defer resp.Body.Close()
}

func sendTelegramDeal(cfg Config, price int, title, id string, savings int) {
	link := BASE_SITE + "/" + id
	msg := fmt.Sprintf("🔥 %d RUB (Save %d RUB)\n%s\nID: %s\n%s", price, savings, title, id, link)
	sendTelegramText(cfg, msg, true)
}

func startPrivateTelegramBot() {
	initCfg := loadConfig()
	if initCfg.TgToken != "" && initCfg.TgChatID != 0 {
		welcomeMsg := fmt.Sprintf("🚀 Avito Radar started!\nWatching %d GPU models (min price: %d RUB).\nType /start for commands.", len(initCfg.Targets), initCfg.MinPrice)
		sendTelegramText(initCfg, welcomeMsg, false)
	}

	var offset int64 = 0
	for {
		cfg := loadConfig()
		if cfg.TgToken == "" || cfg.TgChatID == 0 {
			time.Sleep(10 * time.Second)
			continue
		}
		pollURL := fmt.Sprintf("%s/bot%s/getUpdates?timeout=25&offset=%d", getTelegramBaseURL(cfg), cfg.TgToken, offset)
		client := getTelegramClient(cfg, 30*time.Second)
		resp, err := client.Get(pollURL)
		if err != nil {
			time.Sleep(5 * time.Second)
			continue
		}
		var result struct {
			Ok     bool `json:"ok"`
			Result []struct {
				UpdateID int64 `json:"update_id"`
				Message  struct {
					Chat struct {
						ID int64 `json:"id"`
					} `json:"chat"`
					Text string `json:"text"`
				} `json:"message"`
			} `json:"result"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()

		for _, upd := range result.Result {
			offset = upd.UpdateID + 1
			if upd.Message.Chat.ID != cfg.TgChatID {
				continue
			}
			if strings.HasPrefix(upd.Message.Text, "/start") {
				msg := fmt.Sprintf("👋 Welcome back, Boss!\n\n📡 Avito Radar is online and scanning.\n🎯 Models in watchlist: %d\n💰 Min price filter: %d RUB\n\nCommands:\n/status — check scanner state\n/deals — top 5 saved deals from SQLite", len(cfg.Targets), cfg.MinPrice)
				sendTelegramText(cfg, msg, false)
			} else if strings.HasPrefix(upd.Message.Text, "/status") {
				msg := fmt.Sprintf("📡 Scanner is active! Watching %d models (min %d RUB).", len(cfg.Targets), cfg.MinPrice)
				sendTelegramText(cfg, msg, false)
			} else if strings.HasPrefix(upd.Message.Text, "/deals") && db != nil {
				rows, err := db.Query("SELECT title, price, savings, listing_id FROM deals ORDER BY id DESC LIMIT 5")
				if err == nil {
					var sb strings.Builder
					sb.WriteString("🏆 Last 5 deals in SQLite:\n\n")
					count := 0
					for rows.Next() {
						var t, lid string
						var p, s int
						if rows.Scan(&t, &p, &s, &lid) == nil {
							count++
							sb.WriteString(fmt.Sprintf("%d) %s — %d RUB (Save %d)\n%s/%s\n\n", count, t, p, s, BASE_SITE, lid))
						}
					}
					rows.Close()
					if count == 0 {
						sendTelegramText(cfg, "📭 No deals saved in SQLite yet.", false)
					} else {
						sendTelegramText(cfg, sb.String(), false)
					}
				}
			}
		}
	}
}

func startUDPDiscovery() {
	addr, err := net.ResolveUDPAddr("udp", ":8888")
	if err != nil {
		return
	}
	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		return
	}
	defer conn.Close()

	buf := make([]byte, 64)
	for {
		n, remoteAddr, err := conn.ReadFromUDP(buf)
		if err == nil && strings.TrimSpace(string(buf[:n])) == "FIND_AVITO_SERVER" {
			conn.WriteToUDP([]byte("AVITO_SERVER_HERE"), remoteAddr)
		}
	}
}

func containsStopWord(text string, stopWords []string) bool {
	lower := strings.ToLower(text)
	for _, word := range stopWords {
		if word != "" && strings.Contains(lower, strings.ToLower(word)) {
			return true
		}
	}
	return false
}

func isPostedToday(dateText string) bool {
	lower := strings.ToLower(dateText)
	return strings.Contains(lower, "сегодня") ||
		strings.Contains(lower, "минут") ||
		strings.Contains(lower, "час") ||
		strings.Contains(lower, "только что")
}
func matchTarget(text string, targets []SearchTarget) (SearchTarget, bool) {
	lowerText := strings.ToLower(text)
	var bestMatch SearchTarget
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
		if err == nil && re.MatchString(lowerText) {
			if !matched || len(q) > len(bestMatch.Query) {
				bestMatch = t
				matched = true
			}
		}
	}
	return bestMatch, matched
}

func randomSleep(minSec, maxSec int) {
	sec := minSec + rand.Intn(maxSec-minSec+1)
	time.Sleep(time.Duration(sec) * time.Second)
}

func randomSleepMs(minMs, maxMs int) {
	ms := minMs + rand.Intn(maxMs-minMs+1)
	time.Sleep(time.Duration(ms) * time.Millisecond)
}

func scrollThroughTodayItems(page *rod.Page) {
	moves := 2 + rand.Intn(2)
	for i := 0; i < moves; i++ {
		targetX := float64(250 + rand.Intn(850))
		targetY := float64(180 + rand.Intn(550))
		page.Mouse.MustMoveTo(targetX, targetY)
		randomSleepMs(250, 700)
	}

	for step := 0; step < 6; step++ {
		scrollDown := float64(500 + rand.Intn(350))
		page.Mouse.Scroll(0, scrollDown, 6+rand.Intn(4))
		randomSleepMs(900, 1600)

		dates, err := page.Elements(`[data-marker="item-date"]`)
		if err == nil && len(dates) > 0 {
			lastDate, _ := dates[len(dates)-1].Text()
			if !isPostedToday(lastDate) {
				break
			}
		}
	}

	if rand.Intn(100) < 40 {
		page.Mouse.Scroll(0, -float64(150+rand.Intn(200)), 4)
		randomSleepMs(400, 900)
	}
}

func collectCandidatesFromPage(page *rod.Page, cfg Config, ignored map[string]bool, allowHover bool) []dealCandidate {
	var found []dealCandidate
	items, err := page.Elements(`[data-marker="item"]`)
	if err != nil {
		return found
	}

	for idx, rawItem := range items {
		if idx >= maxItemsPerPage {
			break
		}
		item := rawItem.Timeout(3 * time.Second)
		idPtr, err := item.Attribute("data-item-id")
		if err != nil || idPtr == nil {
			continue
		}
		id := *idPtr
		if ignored[id] {
			continue
		}

		if dateEl, err := item.Element(`[data-marker="item-date"]`); err == nil {
			if dt, _ := dateEl.Text(); !isPostedToday(dt) {
				continue
			}
		}

		fullURL := ""
		if linkEl, err := item.Element(`a[itemprop="url"]`); err == nil {
			if hrefPtr, _ := linkEl.Attribute("href"); hrefPtr != nil {
				if cfg.CitySlug != "" && !strings.HasPrefix(*hrefPtr, cfg.CitySlug) {
					continue
				}
				fullURL = BASE_SITE + *hrefPtr
			}
		}

		titleEl, err := item.Element(`[itemprop="name"]`)
		if err != nil {
			continue
		}
		title, _ := titleEl.Text()
		if containsStopWord(title, cfg.StopWords) {
			continue
		}

		descText := ""
		if descEl, err := item.Element(`[itemprop="description"]`); err == nil {
			descText, _ = descEl.Text()
			if containsStopWord(descText, cfg.StopWords) {
				continue
			}
		}

		target, ok := matchTarget(title, cfg.Targets)
		if !ok && descText != "" {
			target, ok = matchTarget(descText, cfg.Targets)
		}
		if !ok {
			continue
		}

		priceEl, err := item.Element(`[itemprop="price"]`)
		if err != nil {
			continue
		}
		priceStr, _ := priceEl.Attribute("content")
		price, _ := strconv.Atoi(*priceStr)

		if price < cfg.MinPrice || (target.MaxPrice > 0 && price > target.MaxPrice) {
			continue
		}

		savings := 0
		discount := 0.0
		if target.MaxPrice > 0 {
			savings = target.MaxPrice - price
			discount = float64(savings) / float64(target.MaxPrice)
		}

		var elRef *rod.Element
		if allowHover {
			elRef = rawItem
		}

		found = append(found, dealCandidate{
			ad: AdResponse{
				Found: true,
				ID:    id,
				Price: price,
				Title: transliterate(title),
			},
			rawTitle: title,
			model:    target.Query,
			maxPrice: target.MaxPrice,
			savings:  savings,
			discount: discount,
			url:      fullURL,
			el:       elRef,
		})
	}
	return found
}

func startParserLoop() {
	defer func() {
		if r := recover(); r != nil {
			fmt.Printf("\n[CRASH] Parser panic: %v\n", r)
			fmt.Println("Parser cannot continue. Exiting in 5 seconds so port 8080 and deals.db are released...")
			time.Sleep(5 * time.Second)
			os.Exit(1)
		}
	}()
	loadBlockState()
	if wait := time.Until(blockedUntil); wait > 0 {
		sleepWithCountdown(wait, "Cooling down after IP block before launching browser")
	}
	if err := prepareBrowserProfile(); err != nil {
		panic(err)
	}
	cleanDiskCache(nil)

	u := launcher.New().
		UserDataDir("avito-profile").
		Set("remote-debugging-port", "0").
		Leakless(false).
		Headless(false).
		NoSandbox(true).
		MustLaunch()

	browser := rod.New().ControlURL(u).MustConnect()
	defer browser.MustClose()

	page := browser.MustPage("")
	page.MustEvalOnNewDocument(`Object.defineProperty(navigator, 'webdriver', {get: () => undefined})`)
	page.MustSetExtraHeaders("Referer", BASE_SITE+"/")

	page.MustNavigate(BASE_SITE)
	randomSleep(4, 7)

	cycleCount := 0

	for {
		cycleCount++
		if wait := time.Until(blockedUntil); wait > 0 {
			sleepWithCountdown(wait, "Cooling down after IP block")
		}
		cfg := loadConfig()
		ignored := loadIgnoredIDs("ignore.txt")

		feedURL := fmt.Sprintf("%s/%s?s=104&localPriority=1", BASE_SITE, cfg.City)
		fmt.Printf("[Cycle #%d] Scanning filtered feed (%d models in watchlist)...\n", cycleCount, len(cfg.Targets))

		if cycleCount == 1 {
			cleanCatURL := fmt.Sprintf("%s/%s", BASE_SITE, cfg.City)
			_ = page.Timeout(15 * time.Second).Navigate(cleanCatURL)
			randomSleep(3, 5)
			_ = page.Timeout(15 * time.Second).Navigate(feedURL)
		} else {
			_ = page.Timeout(15 * time.Second).Navigate(feedURL)
		}

		randomSleep(5, 8)

		html, err := page.HTML()
		if err == nil && isIPBlockHTML(html) {
			handleIPBlock(cfg)
			continue
		}

		scrollThroughTodayItems(page)
		candidates := collectCandidatesFromPage(page, cfg, ignored, true)

		if cycleCount == 1 {
			fmt.Println("First cycle: scanning page 2 as well (50 positions per page)...")
			randomSleep(25, 45)
			if err2 := page.Timeout(15 * time.Second).Navigate(feedURL + "&p=2"); err2 == nil {
				randomSleep(6, 10)
				html2, err2 := page.HTML()
				if err2 == nil && isIPBlockHTML(html2) {
					handleIPBlock(cfg)
					continue
				}

				scrollThroughTodayItems(page)
				candidates = append(candidates, collectCandidatesFromPage(page, cfg, ignored, false)...)
			}

		}

		if len(candidates) > 0 {
			sort.SliceStable(candidates, func(i, j int) bool {
				if candidates[i].discount == candidates[j].discount {
					return candidates[i].savings > candidates[j].savings
				}
				return candidates[i].discount > candidates[j].discount
			})

			total := len(candidates)
			if total > maxDealsPerCycle {
				candidates = candidates[:maxDealsPerCycle]
			}
			fmt.Printf("Found %d deals, showing top %d by discount...\n", total, len(candidates))

			firstEl := candidates[int(0)].el
			if firstEl != nil {
				_ = firstEl.Timeout(3 * time.Second).Hover()
				randomSleepMs(400, 900)
			}

			if f, err := os.OpenFile("ignore.txt", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); err == nil {
				for _, cand := range candidates {
					f.WriteString("\n" + cand.ad.ID)
				}
				f.Close()
			}

			for idx, cand := range candidates {
				saveDealToDB(cand.ad.ID, cand.rawTitle, cand.model, cand.ad.Price, cand.maxPrice, cand.savings, cand.url)
				sendTelegramDeal(cfg, cand.ad.Price, cand.ad.Title, cand.ad.ID, cand.savings)
				fmt.Printf("==> DEAL #%d/%d: %s | %d RUB (-%.0f%% / %d RUB) | ID: %s\n",
					idx+1, len(candidates), cand.ad.Title, cand.ad.Price, cand.discount*100, cand.savings, cand.ad.ID)
			}

			topDeals := make([]AdResponse, len(candidates))
			for i, cand := range candidates {
				topDeals[i] = cand.ad
			}

			mu.Lock()
			adGeneration++
			gen := adGeneration
			mu.Unlock()

			go func(deals []AdResponse, gen uint64) {
				for _, deal := range deals {
					mu.Lock()
					if gen != adGeneration {
						mu.Unlock()
						return
					}
					latestAd = deal
					mu.Unlock()
					time.Sleep(30 * time.Second)
				}
				mu.Lock()
				if gen == adGeneration && latestAd.ID == deals[len(deals)-1].ID {
					latestAd = AdResponse{Found: false}
				}
				mu.Unlock()
			}(topDeals, gen)
		} else {
			mu.Lock()
			adGeneration++
			latestAd = AdResponse{Found: false}
			mu.Unlock()
			fmt.Println("No matching listings posted today in feed.")
		}

		cleanCycles++
		if cleanCycles >= 3 {
			blockCount = 0
			cleanCycles = 0
			saveBlockState()
		}

		if cycleCount%30 == 0 {
			fmt.Println("Taking a short human break (2-3 mins) and cleaning cache...")
			cleanDiskCache(page)
			randomSleep(120, 180)
		} else {
			waitMin := cfg.CycleWaitMinSec
			if waitMin <= 0 {
				waitMin = 90
			}
			waitMax := cfg.CycleWaitMaxSec
			if waitMax < waitMin {
				waitMax = waitMin
			}
			waitSec := waitMin + rand.Intn(waitMax-waitMin+1)
			fmt.Printf("Waiting %d seconds before Cycle #%d...\n", waitSec, cycleCount+1)
			time.Sleep(time.Duration(waitSec) * time.Second)
		}
	}

}

func loadIgnoredIDs(filename string) map[string]bool {
	res := make(map[string]bool)
	data, err := os.ReadFile(filename)
	if err != nil {
		return res
	}
	re := regexp.MustCompile(`\d+`)
	for _, line := range strings.Split(string(data), "\n") {
		id := re.FindString(line)
		if id != "" {
			res[id] = true
		}
	}
	return res
}

func transliterate(s string) string {
	tr := map[rune]string{
		'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e", 'ё': "e",
		'ж': "zh", 'з': "z", 'и': "i", 'й': "y", 'к': "k", 'л': "l", 'м': "m",
		'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u",
		'ф': "f", 'х': "h", 'ц': "ts", 'ч': "ch", 'ш': "sh", 'щ': "sch", 'ъ': "",
		'ы': "y", 'ь': "", 'э': "e", 'ю': "yu", 'я': "ya",
		'А': "A", 'Б': "B", 'В': "V", 'Г': "G", 'Д': "D", 'Е': "E", 'Ё': "E",
		'Ж': "Zh", 'З': "Z", 'И': "I", 'Й': "Y", 'К': "K", 'Л': "L", 'М': "M",
		'Н': "N", 'О': "O", 'П': "P", 'Р': "R", 'С': "S", 'Т': "T", 'У': "U",
		'Ф': "F", 'Х': "H", 'Ц': "Ts", 'Ч': "Ch", 'Ш': "Sh", 'Щ': "Sch", 'Ъ': "",
		'Ы': "Y", 'Ь': "", 'Э': "E", 'Ю': "Yu", 'Я': "Ya",
	}
	var out strings.Builder
	for _, r := range s {
		if val, ok := tr[r]; ok {
			out.WriteString(val)
		} else {
			out.WriteRune(r)
		}
	}
	return out.String()
}
