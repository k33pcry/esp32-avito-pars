package main

import (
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
    "github.com/go-rod/rod/lib/proto"
    "github.com/gofiber/fiber/v3"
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

var (
    latestAd AdResponse
    mu       sync.RWMutex
)

func main() {
    go startUDPDiscovery()
    go startParserLoop()

    app := fiber.New()

    app.Get("/rx6600", func(c fiber.Ctx) error {
        mu.RLock()
        defer mu.RUnlock()
        return c.JSON(latestAd)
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
        mu.Unlock()

        return c.SendString("ID " + id + " added to ignore.txt")
    })

    fmt.Println("Server started on port 8080...")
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
        City:      "saratov/tovary_dlya_kompyutera/komplektuyuschie/videokarty-ASgBAgICAkTGB~pm7gmmZw",
        CitySlug:  "/saratov/",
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
func matchTarget(title string, targets []SearchTarget) (SearchTarget, bool) {
    lowerTitle := strings.ToLower(title)
    var bestMatch SearchTarget
    matched := false

    for _, t := range targets {
        q := strings.ToLower(strings.TrimSpace(t.Query))
        if q != "" && strings.Contains(lowerTitle, q) {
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

func simulateHumanBehavior(page *rod.Page) {
    moves := 2 + rand.Intn(2)
    for i := 0; i < moves; i++ {
        targetX := float64(250 + rand.Intn(850))
        targetY := float64(180 + rand.Intn(550))
        steps := 8 + rand.Intn(10)
        page.Mouse.MoveLinear(proto.Point{X: targetX, Y: targetY}, steps)
        randomSleepMs(300, 900)
    }

    scrollDown := float64(350 + rand.Intn(450))
    page.Mouse.Scroll(0, scrollDown, 6+rand.Intn(5))
    randomSleepMs(800, 1800)

    if rand.Intn(100) < 45 {
        scrollUp := -float64(100 + rand.Intn(200))
        page.Mouse.Scroll(0, scrollUp, 4+rand.Intn(4))
        randomSleepMs(500, 1200)
    }
}

func startParserLoop() {
    killOldParserChrome()

    l := launcher.New().
        Leakless(false).
        Headless(false).
        UserDataDir("chrome-profile").
        Set("disable-blink-features", "AutomationControlled")

    if path, exists := launcher.LookPath(); exists {
        fmt.Println("Using system browser:", path)
        l = l.Bin(path)
    }

    u := l.MustLaunch()
    browser := rod.New().ControlURL(u).MustConnect()
    defer browser.MustClose()

    page := browser.MustPage("")
    page.MustEvalOnNewDocument(`Object.defineProperty(navigator, 'webdriver', {get: () => undefined})`)

    page.MustNavigate(BASE_SITE)
    randomSleep(4, 7)
    simulateHumanBehavior(page)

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
            page.Mouse.Scroll(0, -1000, 5)
            randomSleepMs(500, 1200)
            searchBtn, err := page.Element(`[data-marker="search-form/submit-button"]`)
            if err == nil {
                searchBtn.Hover()
                randomSleepMs(200, 500)
                searchBtn.MustClick()
            } else {
                page.MustNavigate(feedURL)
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

        simulateHumanBehavior(page)

        var freshAd AdResponse
        items, err := page.Elements(`[data-marker="item"]`)

        if err == nil {
            for idx, item := range items {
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
                    if !isPostedToday(dateEl.MustText()) {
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

                target, ok := matchTarget(title, cfg.Targets)
                if !ok {
                    continue
                }

                descEl, err := item.Element(`[itemprop="description"]`)
                if err == nil {
                    if containsStopWord(descEl.MustText(), cfg.StopWords) {
                        continue
                    }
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

                if idx < 10 {
                    item.Hover()
                    randomSleepMs(400, 900)
                }

                freshAd = AdResponse{
                    Found: true,
                    ID:    id,
                    Price: price,
                    Title: transliterate(title),
                }
                break
            }
        }

        if freshAd.Found {
            mu.Lock()
            latestAd = freshAd
            mu.Unlock()
            fmt.Printf("==> TODAY'S DEAL FOUND: %s | %d RUB | ID: %s\n", freshAd.Title, freshAd.Price, freshAd.ID)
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
            randomSleep(180, 300)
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
