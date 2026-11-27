package main

import (
    "database/sql"
    "encoding/json"
    "fmt"
    "math/rand"
    "net"
    "os"
    "os/exec"
    "regexp"
    "strconv"
    "strings"
    "sync"
    "time"

    "github.com/go-rod/rod"
    "github.com/go-rod/rod/lib/launcher"
    "github.com/gofiber/fiber/v3"
    _ "modernc.org/sqlite"
)

const BASE_SITE = "https://www.avito.ru"

type SearchTarget struct {
    Query    string `json:"query"`
    MaxPrice int    `json:"max_price"`
}

type Config struct {
    City      string         `json:"city"`
    CitySlug  string         `json:"city_slug"`
    MinPrice  int            `json:"min_price"`
    StopWords []string       `json:"stop_words"`
    Targets   []SearchTarget `json:"targets"`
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

var (
    latestAd AdResponse
    mu       sync.RWMutex
    db       *sql.DB
)

func initDB() {
    var err error
    db, err = sql.Open("sqlite", "deals.db")
    if err != nil {
        fmt.Println("Failed to open SQLite database:", err)
        return
    }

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
    initDB()
    if db != nil {
        defer db.Close()
    }

    go startUDPDiscovery()
    go startParserLoop()

    app := fiber.New()

    // Endpoint polled by ESP32
    app.Get("/rx6600", func(c fiber.Ctx) error {
        mu.RLock()
        defer mu.RUnlock()
        return c.JSON(latestAd)
    })

    // View saved deals history from SQLite ordered by highest savings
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

    // Add listing ID to blacklist and immediately clear it from the ESP32 display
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
        mu.Unlock()

        return c.SendString("ID " + id + " added to ignore.txt")
    })

    fmt.Println("Server started on port 8080 (SQLite logging enabled)...")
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
        City:      "moskva/tovary_dlya_kompyutera/komplektuyuschie/videokarty-ASgBAgICAkTGB~pm7gmmZw",
        CitySlug:  "/moskva/",
        MinPrice:  12000,
        StopWords: []string{"нерабоч", "на запчасти", "артефакт", "коробка", "куплю"},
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
    randomSleep(4, 7)

    cycleCount := 0

    for {
        cycleCount++
        cfg := loadConfig()
        ignored := loadIgnoredIDs("ignore.txt")

        feedURL := fmt.Sprintf("%s/%s?s=104&localPriority=1", BASE_SITE, cfg.City)
        fmt.Printf("[Cycle #%d] Scanning fresh category feed (%d models in watchlist)...\n", cycleCount, len(cfg.Targets))

        if cycleCount == 1 {
            page.MustNavigate(feedURL)
        } else {
            page.Mouse.Scroll(0, -3000, 6)
            randomSleepMs(500, 1200)
            searchBtn, err := page.Timeout(5 * time.Second).Element(`[data-marker="search-form/submit-button"]`)
            if err == nil {
                _ = searchBtn.Timeout(5 * time.Second).Click("left", 1)
            } else {
                _ = page.Timeout(15 * time.Second).Navigate(feedURL)
            }
        }

        randomSleep(6, 10)

        html, err := page.HTML()
        if err == nil {
            lowerHTML := strings.ToLower(html)
            if strings.Contains(lowerHTML, "доступ ограничен") || strings.Contains(lowerHTML, "проблема с ip") {
                fmt.Println("WARNING: IP block / Captcha detected! Waiting 3 mins (or solve captcha in browser to resume immediately)...")
                for i := 0; i < 12; i++ {
                    time.Sleep(15 * time.Second)
                    h, e := page.HTML()
                    if e == nil && !strings.Contains(strings.ToLower(h), "доступ ограничен") && !strings.Contains(strings.ToLower(h), "проблема с ip") {
                        fmt.Println("Block/Captcha cleared! Resuming scan...")
                        break
                    }
                }
                continue
            }
        }

        scrollThroughTodayItems(page)

        type dealCandidate struct {
            ad       AdResponse
            rawTitle string
            model    string
            maxPrice int
            savings  int
            url      string
            el       *rod.Element
        }
        var candidates []dealCandidate

        items, err := page.Elements(`[data-marker="item"]`)

        if err == nil {
            for _, rawItem := range items {
                item := rawItem.Timeout(3 * time.Second)
                idPtr, err := item.Attribute("data-item-id")
                if err != nil || idPtr == nil {
                    continue
                }
                id := *idPtr

                if ignored[id] {
                    continue
                }

                dateEl, err := item.Element(`[data-marker="item-date"]`)
                if err == nil {
                    dt, _ := dateEl.Text()
                    if !isPostedToday(dt) {
                        continue
                    }
                }

                fullURL := ""
                linkEl, err := item.Element(`a[itemprop="url"]`)
                if err == nil {
                    hrefPtr, _ := linkEl.Attribute("href")
                    if hrefPtr != nil {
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
                descEl, err := item.Element(`[itemprop="description"]`)
                if err == nil {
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
                if target.MaxPrice > 0 {
                    savings = target.MaxPrice - price
                }

                candidates = append(candidates, dealCandidate{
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
                    url:      fullURL,
                    el:       rawItem,
                })
            }
        }

        if len(candidates) > 0 {
            for i := 0; i < len(candidates); i++ {
                for j := i + 1; j < len(candidates); j++ {
                    if candidates[j].savings > candidates[i].savings {
                        candidates[i], candidates[j] = candidates[j], candidates[i]
                    }
                }
            }

            if len(candidates) > 5 {
                candidates = candidates[:5]
            }

            if candidates[0].el != nil {
                _ = candidates[0].el.Timeout(3 * time.Second).Hover()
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
                fmt.Printf("==> DEAL #%d/%d: %s | %d RUB (Save %d RUB) | ID: %s\n", idx+1, len(candidates), cand.ad.Title, cand.ad.Price, cand.savings, cand.ad.ID)
            }

            topDeals := make([]AdResponse, len(candidates))
            for i, cand := range candidates {
                topDeals[i] = cand.ad
            }

            go func(deals []AdResponse) {
                for _, deal := range deals {
                    mu.Lock()
                    latestAd = deal
                    mu.Unlock()
                    time.Sleep(30 * time.Second)
                }
                mu.Lock()
                if latestAd.ID == deals[len(deals)-1].ID {
                    latestAd = AdResponse{Found: false}
                }
                mu.Unlock()
            }(topDeals)
        } else if err == nil && len(items) > 0 {
            mu.Lock()
            latestAd = AdResponse{Found: false}
            mu.Unlock()
            fmt.Println("No matching listings posted today in feed.")
        }

        if cycleCount%12 == 0 {
            fmt.Println("Taking a short human break (6-8 mins)...")
            randomSleep(360, 480)
        } else {
            waitSec := 140 + rand.Intn(31)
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

