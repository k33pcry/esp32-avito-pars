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
    "github.com/go-rod/stealth"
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

// Match listing title against targets list (checks longer/more specific model names first, e.g., "rx 6600 xt" before "rx 6600")
func matchTarget(title string, targets []SearchTarget) (SearchTarget, bool) {
    lowerTitle := strings.ToLower(title)
    var bestMatch SearchTarget
    matched := false

    for _, t := range targets {
        q := strings.ToLower(strings.TrimSpace(t.Query))
        if q != "" && strings.Contains(lowerTitle, q) {
            // Prefer longer query match so "rtx 3070 ti" overrides "rtx 3070"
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

func startParserLoop() {
    killOldParserChrome()

    u := launcher.New().
        Leakless(false).
        Headless(false).
        UserDataDir("chrome-profile").
        Set("disable-blink-features", "AutomationControlled").
        MustLaunch()

    browser := rod.New().ControlURL(u).MustConnect()
    defer browser.MustClose()

    page := stealth.MustPage(browser)
    page.MustNavigate(BASE_SITE)
    randomSleep(4, 7)

    for {
        cfg := loadConfig()
        ignored := loadIgnoredIDs("ignore.txt")

        // Open ONLY ONE general category page sorted by newest (s=104) instead of 16 separate requests!
        feedURL := fmt.Sprintf("%s/%s?s=104&localPriority=1", BASE_SITE, cfg.City)
        fmt.Printf("Scanning fresh category feed (%d models in watchlist)...\n", len(cfg.Targets))

        page.MustNavigate(feedURL)
        randomSleep(6, 10)

        html, err := page.HTML()
        if err == nil {
            lowerHTML := strings.ToLower(html)
            if strings.Contains(lowerHTML, "доступ ограничен") || strings.Contains(lowerHTML, "проблема с ip") {
                fmt.Println("WARNING: IP block / Captcha detected! Pausing for 15 minutes...")
                time.Sleep(15 * time.Minute)
                continue
            }
        }

        // Simulate human scroll to load lazy items
        page.Mouse.Scroll(0, float64(400+rand.Intn(500)), 6)
        randomSleep(2, 4)

        var freshAd AdResponse
        items, err := page.Elements(`[data-marker="item"]`)

        if err == nil {
            for _, item := range items {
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

                // Check if the card matches any of the 16 models in config.json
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

                // Check against the specific model's max_price from config.json
                if price < cfg.MinPrice || (target.MaxPrice > 0 && price > target.MaxPrice) {
                    continue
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

        // Wait 3 to 5 minutes before next single-page check
        randomSleep(180, 300)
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

