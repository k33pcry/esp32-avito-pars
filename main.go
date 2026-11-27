package main

import (
    "encoding/json"
    "fmt"
    "net"
    "net/url"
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

    // Endpoint polled by ESP32
    app.Get("/rx6600", func(c fiber.Ctx) error {
        mu.RLock()
        defer mu.RUnlock()
        return c.JSON(latestAd)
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

    fmt.Println("Server started on port 8080...")
    app.Listen(":8080")
}

// Terminate lingering parser Chrome processes using chrome-profile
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
        MinPrice:  10000,
        StopWords: []string{"нерабоч", "на запчасти", "артефакт", "коробка", "куплю"},
        Targets: []SearchTarget{
            {Query: "rx 6600", MaxPrice: 15500},
            {Query: "rx 6700 xt", MaxPrice: 21000},
            {Query: "rx 6800 xt", MaxPrice: 27000},
            {Query: "rtx 4060", MaxPrice: 24000},
        },
    }
    data, err := os.ReadFile("config.json")
    if err == nil {
        json.Unmarshal(data, &cfg)
    }
    return cfg
}

// UDP broadcast listener for automatic server IP discovery by ESP32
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

// Check if the listing was posted today
func isPostedToday(dateText string) bool {
    lower := strings.ToLower(dateText)
    return strings.Contains(lower, "сегодня") ||
        strings.Contains(lower, "минут") ||
        strings.Contains(lower, "час") ||
        strings.Contains(lower, "только что")
}

func startParserLoop() {
    killOldParserChrome()

    u := launcher.New().
        Leakless(false).
        Headless(false).
        UserDataDir("chrome-profile").
        MustLaunch()

    browser := rod.New().ControlURL(u).MustConnect()
    defer browser.MustClose()

    page := browser.MustPage(BASE_SITE)

    for {
        cfg := loadConfig()
        ignored := loadIgnoredIDs("ignore.txt")

        var freshAd AdResponse
        totalItemsChecked := 0

        for _, target := range cfg.Targets {
            // s=104 (newest first), localPriority=1 (selected city only)
            searchURL := fmt.Sprintf("%s/%s?q=%s&s=104&localPriority=1", BASE_SITE, cfg.City, url.QueryEscape(target.Query))
            fmt.Printf("Checking today's [%s] up to %d RUB...\n", target.Query, target.MaxPrice)

            page.MustNavigate(searchURL)
            time.Sleep(7 * time.Second)

            items, err := page.Elements(`[data-marker="item"]`)
            if err != nil {
                continue
            }
            totalItemsChecked += len(items)

            for _, item := range items {
                // 1. Extract listing ID
                idPtr, err := item.Attribute("data-item-id")
                if err != nil || idPtr == nil {
                    continue
                }
                id := *idPtr

                // 2. Skip blacklisted IDs
                if ignored[id] {
                    continue
                }

                // 3. Enforce today-only listings
                dateEl, err := item.Element(`[data-marker="item-date"]`)
                if err == nil {
                    if !isPostedToday(dateEl.MustText()) {
                        continue
                    }
                }

                // 4. Enforce city match via listing URL prefix
                linkEl, err := item.Element(`a[itemprop="url"]`)
                if err == nil {
                    hrefPtr, _ := linkEl.Attribute("href")
                    if hrefPtr != nil && cfg.CitySlug != "" {
                        if !strings.HasPrefix(*hrefPtr, cfg.CitySlug) {
                            continue
                        }
                    }
                }

                // 5. Read title and filter out stop-words
                titleEl, err := item.Element(`[itemprop="name"]`)
                if err != nil {
                    continue
                }
                title := titleEl.MustText()
                if containsStopWord(title, cfg.StopWords) {
                    continue
                }

                // 6. Read snippet description (if available) and check stop-words
                descEl, err := item.Element(`[itemprop="description"]`)
                if err == nil {
                    if containsStopWord(descEl.MustText(), cfg.StopWords) {
                        continue
                    }
                }

                // 7. Validate price range
                priceEl, err := item.Element(`[itemprop="price"]`)
                if err != nil {
                    continue
                }
                priceStr, _ := priceEl.Attribute("content")
                price, _ := strconv.Atoi(*priceStr)

                if price < cfg.MinPrice || (target.MaxPrice > 0 && price > target.MaxPrice) {
                    continue
                }

                // Found today's newest matching listing
                freshAd = AdResponse{
                    Found: true,
                    ID:    id,
                    Price: price,
                    Title: transliterate(title),
                }
                break
            }

            if freshAd.Found {
                break
            }

            time.Sleep(3 * time.Second)
        }

        if freshAd.Found {
            mu.Lock()
            latestAd = freshAd
            mu.Unlock()
            fmt.Printf("==> TODAY'S DEAL FOUND: %s | %d RUB | ID: %s\n", freshAd.Title, freshAd.Price, freshAd.ID)
        } else if totalItemsChecked > 0 {
            mu.Lock()
            latestAd = AdResponse{Found: false}
            mu.Unlock()
            fmt.Println("No listings posted today matching criteria.")
        }

        time.Sleep(3 * time.Minute)
    }
}

// Parse ignore.txt into a lookup map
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

// Transliterate Cyrillic characters to Latin for SSD1306 OLED compatibility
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
