package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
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

const BASE_SITE = "https://avito.ru"
const SHORT_SITE = "https://avito.ru"
const MAX_DEALS = 10

type SearchTarget struct {
	Query    string `json:"query"`
	MaxPrice int    `json:"max_price"`
}

type Config struct {
	TgToken             string         `json:"tg_token"`
	TgChatID            int64          `json:"tg_chat_id"`
	TgAPIURL            string         `json:"tg_api_url"`
	City                string         `json:"city"`
	CitySlug            string         `json:"city_slug"`
	MinPrice            int            `json:"min_price"`
	CycleWaitMinSec     int            `json:"cycle_wait_min_sec"`
	CycleWaitMaxSec     int            `json:"cycle_wait_max_sec"`
	MaxPages            int            `json:"max_pages"`
	ScrollStepMinPx     int            `json:"scroll_step_min_px"`
	ScrollStepMaxPx     int            `json:"scroll_step_max_px"`
	MaxScrollSteps      int            `json:"max_scroll_steps"`
	IdleScrollLimit     int            `json:"idle_scroll_limit"`
	DisplaySlotSec      int            `json:"display_slot_sec"`
	LongBreakEvery      int            `json:"long_break_every"`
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

type DealCandidate struct {
	Ad       AdResponse
	RawTitle string
	ShortURL string
	Savings  int
	Element  *rod.Element
}

var (
	latestAd   AdResponse
	topDeals   []AdResponse
	queueToken int
	mu         sync.RWMutex
	db         *sql.DB
)

func initDB() {
	var err error
	db, err = sql.Open("sqlite", "deals.db")
	if err != nil {
		fmt.Printf("[DB ERROR] Не удалось открыть deals.db: %v\n", err)
		return
	}

	query := `
	CREATE TABLE IF NOT EXISTS deals (
		id TEXT PRIMARY KEY,
		title TEXT,
		price INTEGER,
		savings INTEGER,
		url TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);`
	if _, err := db.Exec(query); err != nil {
		fmt.Printf("[DB ERROR] Не удалось создать таблицу deals: %v\n", err)
		return
	}
	fmt.Println("[DB OK] База данных deals.db готова")
}

func saveDealToDB(c DealCandidate) {
	if db == nil {
		return
	}
	_, err := db.Exec(
		`INSERT OR IGNORE INTO deals (id, title, price, savings, url) VALUES (?, ?, ?, ?, ?)`,
		c.Ad.ID, c.RawTitle, c.Ad.Price, c.Savings, c.ShortURL,
	)
	if err != nil {
		fmt.Printf("[DB ERROR] Ошибка записи лота %s: %v\n", c.Ad.ID, err)
	}
}

func main() {
	initDB()
	if db != nil {
		defer db.Close()
	}

	go startUDPDiscovery()
	go startParserLoop()

	app := fiber.New()

	app.Get("/rx6600", func(c fiber.Ctx) error {
		mu.RLock()
		defer mu.RUnlock()
		return c.JSON(latestAd)
	})

	app.Get("/top10", func(c fiber.Ctx) error {
		mu.RLock()
		defer mu.RUnlock()
		return c.JSON(topDeals)
	})

	app.Get("/history", func(c fiber.Ctx) error {
		if db == nil {
			return c.Status(500).SendString("DB not initialized")
		}
		rows, err := db.Query(`SELECT id, title, price, savings, url, created_at FROM deals ORDER BY created_at DESC LIMIT 200`)
		if err != nil {
			return c.Status(500).SendString(err.Error())
		}
		defer rows.Close()

		var sb strings.Builder
		sb.WriteString(`<html><head><meta charset="utf-8"><title>Найденные объявления</title></head><body><h2>История находок (SQLite)</h2><table border="1" cellpadding="6" cellspacing="0"><tr><th>Время</th><th>Название</th><th>Цена</th><th>Выгода</th><th>Ссылка</th></tr>`)
		for rows.Next() {
			var id, title, url, createdAt string
			var price, savings int
			if err := rows.Scan(&id, &title, &price, &savings, &url, &createdAt); err == nil {
				sb.WriteString(fmt.Sprintf(`<tr><td>%s</td><td>%s</td><td>%d ₽</td><td>%d ₽</td><td><a href="%s" target="_blank">%s</a></td></tr>`,
					createdAt, escapeHTML(title), price, savings, url, url))
			}
		}
		sb.WriteString(`</table></body></html>`)
		c.Set("Content-Type", "text/html; charset=utf-8")
		return c.SendString(sb.String())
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
		if latestAd.ID == id {
			latestAd = AdResponse{Found: false}
		}
		for i, d := range topDeals {
			if d.ID == id {
				topDeals = append(topDeals[:i], topDeals[i+1:]...)
				break
			}
		}
		mu.Unlock()

		return c.SendString("ID " + id + " added to ignore.txt")
	})

	fmt.Println("Server started on port 8080... (History: http://localhost:8080/history)")
	app.Listen(":8080")
}
func killOldParserChrome() {
	fmt.Println("Cleaning up lingering parser browser processes...")
	cmd := exec.Command("powershell", "-NoProfile", "-Command",
		"Get-CimInstance Win32_Process -Filter \"Name = 'chrome.exe' AND CommandLine LIKE '%chrome-profile%'\" | Invoke-CimMethod -MethodName Terminate")
	cmd.Run()
	time.Sleep(1 * time.Second)
}

func loadConfig() Config {
	cfg := Config{
		TgAPIURL:            "https://telegram.org",
		City:                "all/tovary_dlya_kompyutera/komplektuyuschie/operativnaya_pamyat-ASgBAgICAkTGB~pm7gnYZw",
		MinPrice:            1500,
		CycleWaitMinSec:     30,
		CycleWaitMaxSec:     30,
		MaxPages:            2,
		ScrollStepMinPx:     400,
		ScrollStepMaxPx:     600,
		MaxScrollSteps:      40,
		IdleScrollLimit:     3,
		DisplaySlotSec:      45,
		LongBreakEvery:      0,
		BlockCooldownMinSec: 120,
		BlockCooldownMaxSec: 120,
	}

	data, err := os.ReadFile("config.json")
	if err != nil {
		wd, _ := os.Getwd()
		fmt.Printf("[CONFIG ERROR] Не удалось прочитать config.json в папке %s: %v\n", wd, err)
		return cfg
	}

	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})

	if err := json.Unmarshal(data, &cfg); err != nil {
		fmt.Printf("[CONFIG ERROR] Ошибка формата JSON: %v\n", err)
		return cfg
	}

	if cfg.MaxPages < 1 {
		cfg.MaxPages = 1
	}
	if cfg.DisplaySlotSec < 5 {
		cfg.DisplaySlotSec = 45
	}
	if cfg.TgAPIURL == "" {
		cfg.TgAPIURL = "https://telegram.org"
	}

	fmt.Println("[CONFIG OK] Настройки успешно загружены из config.json")
	return cfg
}

func sendTelegram(cfg Config, text string) {
	if cfg.TgToken == "" || cfg.TgChatID == 0 {
		return
	}
	baseURL := strings.TrimRight(cfg.TgAPIURL, "/")
	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", baseURL, cfg.TgToken)

	payload := map[string]interface{}{
		"chat_id":                  cfg.TgChatID,
		"text":                     text,
		"parse_mode":               "HTML",
		"disable_web_page_preview": false,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}

	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.Post(endpoint, "application/json", bytes.NewBuffer(body))
	if err != nil {
		fmt.Printf("[TG ERROR] %v\n", err)
		return
	}
	defer resp.Body.Close()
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
	if maxSec < minSec {
		maxSec = minSec
	}
	sec := minSec
	if maxSec > minSec {
		sec += rand.Intn(maxSec - minSec + 1)
	}
	time.Sleep(time.Duration(sec) * time.Second)
}

func randomSleepMs(minMs, maxMs int) {
	if maxMs < minMs {
		maxMs = minMs
	}
	ms := minMs
	if maxMs > minMs {
		ms += rand.Intn(maxMs - minMs + 1)
	}
	time.Sleep(time.Duration(ms) * time.Millisecond)
}

func scrollThroughTodayItems(page *rod.Page, cfg Config) {
	minStep := cfg.ScrollStepMinPx
	if minStep <= 0 {
		minStep = 400
	}
	maxStep := cfg.ScrollStepMaxPx
	if maxStep < minStep {
		maxStep = minStep + 200
	}
	maxSteps := cfg.MaxScrollSteps
	if maxSteps <= 0 {
		maxSteps = 40
	}
	idleLimit := cfg.IdleScrollLimit
	if idleLimit <= 0 {
		idleLimit = 3
	}

	moves := 2 + rand.Intn(2)
	for i := 0; i < moves; i++ {
		targetX := float64(250 + rand.Intn(850))
		targetY := float64(180 + rand.Intn(550))
		page.Mouse.MustMoveTo(targetX, targetY)
		randomSleepMs(200, 550)
	}

	prevCount := 0
	idleCount := 0

	for step := 0; step < maxSteps; step++ {
		scrollDown := float64(minStep + rand.Intn(maxStep-minStep+1))
		page.Mouse.Scroll(0, scrollDown, 5+rand.Intn(4))
		randomSleepMs(750, 1350)

		dates, err := page.Elements(`[data-marker="item-date"]`)
		if err == nil && len(dates) > 0 {
			lastDate := dates[len(dates)-1].MustText()
			if !isPostedToday(lastDate) {
				break
			}
			if len(dates) == prevCount {
				idleCount++
				if idleCount >= idleLimit {
					break
				}
			} else {
				prevCount = len(dates)
				idleCount = 0
			}
		}
	}
}
func broadcastDealsQueue(deals []AdResponse, slotSec int) {
	mu.Lock()
	queueToken++
	currentToken := queueToken
	topDeals = deals
	mu.Unlock()

	go func(token int, list []AdResponse) {
		for _, ad := range list {
			mu.Lock()
			if queueToken != token {
				mu.Unlock()
				return
			}
			latestAd = ad
			mu.Unlock()

			time.Sleep(time.Duration(slotSec) * time.Second)
		}

		mu.Lock()
		if queueToken == token {
			latestAd = AdResponse{Found: false}
		}
		mu.Unlock()
	}(currentToken, deals)
}

func startParserLoop() {
	killOldParserChrome()

	u := launcher.New().
		Leakless(false).
		Headless(false).
		NoSandbox(true).
		MustLaunch()

	browser := rod.New().ControlURL(u).MustConnect()
	defer browser.MustClose()

	page := browser.MustPage("")
	page.MustEvalOnNewDocument(`Object.defineProperty(navigator, 'webdriver', {get: () => undefined})`)

	page.MustNavigate(BASE_SITE)
	randomSleep(4, 6)

	cycleCount := 0

	for {
		cycleCount++
		cfg := loadConfig()
		ignored := loadIgnoredIDs("ignore.txt")

		fmt.Printf("[Cycle #%d] Scanning feed across %d page(s) (%d targets)...\n", cycleCount, cfg.MaxPages, len(cfg.Targets))

		var candidates []DealCandidate
		seenInCycle := make(map[string]bool)
		blocked := false

		for p := 1; p <= cfg.MaxPages; p++ {
			feedURL := fmt.Sprintf("%s/%s?p=%d&s=104", BASE_SITE, cfg.City, p)
			_ = page.Timeout(20 * time.Second).Navigate(feedURL)
			randomSleep(5, 8)

			html, err := page.HTML()
			if err == nil {
				lowerHTML := strings.ToLower(html)
				if strings.Contains(lowerHTML, "доступ ограничен") || strings.Contains(lowerHTML, "проблема с ip") {
					fmt.Printf("WARNING: IP block / Captcha detected! Waiting %d-%d sec...\n", cfg.BlockCooldownMinSec, cfg.BlockCooldownMaxSec)
					randomSleep(cfg.BlockCooldownMinSec, cfg.BlockCooldownMaxSec)
					blocked = true
					break
				}
			}

			scrollThroughTodayItems(page, cfg)

			items, err := page.Elements(`[data-marker="item"]`)
			if err != nil {
				continue
			}

			reachedYesterday := false

			for _, item := range items {
				idPtr, err := item.Attribute("data-item-id")
				if err != nil || idPtr == nil {
					continue
				}
				id := *idPtr

				if ignored[id] || seenInCycle[id] {
					continue
				}

				dateEl, err := item.Element(`[data-marker="item-date"]`)
				if err == nil {
					if !isPostedToday(dateEl.MustText()) {
						reachedYesterday = true
						continue
					}
				}

				linkEl, err := item.Element(`a[itemprop="url"]`)
				if err == nil {
					hrefPtr, _ := linkEl.Attribute("href")
					if hrefPtr != nil && cfg.CitySlug != "" {
						if !strings.HasPrefix(*hrefPtr, cfg.CitySlug) {
							continue
						}
					}
				}

				titleEl, err := item.Element(`[itemprop="name"]`)
				if err != nil {
					continue
				}
				title := titleEl.MustText()
				if containsStopWord(title, cfg.StopWords) {
					continue
				}

				descText := ""
				descEl, err := item.Element(`[itemprop="description"]`)
				if err == nil {
					descText = descEl.MustText()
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
				if target.MaxPrice > 0 {
					savings = target.MaxPrice - price
				}

				shortURL := fmt.Sprintf("%s/%s", SHORT_SITE, id)

				seenInCycle[id] = true
				candidates = append(candidates, DealCandidate{
					Savings:  savings,
					Element:  item,
					RawTitle: title,
					ShortURL: shortURL,
					Ad: AdResponse{
						Found: true,
						ID:    id,
						Price: price,
						Title: transliterate(title),
					},
				})
			}

			if reachedYesterday {
				break
			}
		}

		if blocked {
			continue
		}

		if len(candidates) > 0 {
			sort.Slice(candidates, func(i, j int) bool {
				return candidates[i].Savings > candidates[j].Savings
			})

			if len(candidates) > MAX_DEALS {
				candidates = candidates[:MAX_DEALS]
			}

			if candidates[0].Element != nil {
				_ = candidates[0].Element.Hover()
				randomSleepMs(300, 700)
			}

			var selectedAds []AdResponse
			var tgLines []string
			tgLines = append(tgLines, fmt.Sprintf("🔥 <b>Найдены лоты (%d шт.):</b>\n", len(candidates)))

			fmt.Printf("==> FOUND %d TODAY'S DEALS (TOP-%d):\n", len(candidates), MAX_DEALS)

			f, fileErr := os.OpenFile("ignore.txt", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
			for idx, c := range candidates {
				selectedAds = append(selectedAds, c.Ad)
				saveDealToDB(c)
				fmt.Printf("   #%d: %s | %d RUB (Save %d RUB) | %s\n", idx+1, c.Ad.Title, c.Ad.Price, c.Savings, c.ShortURL)
				tgLines = append(tgLines, fmt.Sprintf("%d. <b>%d ₽</b> (-%d ₽) — <a href=\"%s\">%s</a>", idx+1, c.Ad.Price, c.Savings, c.ShortURL, escapeHTML(c.RawTitle)))
				if fileErr == nil {
					f.WriteString("\n" + c.Ad.ID)
				}
			}
			if fileErr == nil {
				f.Close()
			}

			go sendTelegram(cfg, strings.Join(tgLines, "\n"))
			broadcastDealsQueue(selectedAds, cfg.DisplaySlotSec)
		} else {
			mu.Lock()
			queueToken++
			latestAd = AdResponse{Found: false}
			topDeals = nil
			mu.Unlock()
			fmt.Println("No matching listings posted today in feed.")
		}

		if cfg.LongBreakEvery > 0 && cycleCount%cfg.LongBreakEvery == 0 {
			fmt.Println("Taking a short human break (6-8 mins)...")
			randomSleep(360, 480)
		} else {
			waitMin := cfg.CycleWaitMinSec
			if waitMin <= 0 {
				waitMin = 30
			}
			waitMax := cfg.CycleWaitMaxSec
			if waitMax < waitMin {
				waitMax = waitMin
			}
			waitSec := waitMin
			if waitMax > waitMin {
				waitSec += rand.Intn(waitMax - waitMin + 1)
			}
			fmt.Printf("Waiting %d seconds before Cycle #%d...\n", waitSec, cycleCount+1)
			time.Sleep(time.Duration(waitSec) * time.Second)
		}
	}
}

func escapeHTML(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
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
