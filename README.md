# 📡 ESP32 Avito Radar

A desktop IoT monitor for tracking fresh deals on Avito, built with **ESP32**, an **SSD1306** OLED display, and a **Go** backend parser.

The system continuously monitors new listings matching your target models and budget, filters out irrelevant items (other cities, broken hardware, blacklisted IDs, outdated posts), and displays the price, title, and listing ID right on your desk.

---

## 🏗 Architecture

``text
[ Avito (Fresh Category Feed) ]
        │  Stealth Chromium automation (go-rod + human behavior simulation)
        ▼
[ Local PC Server (Go + Fiber v3) ] ──► Matches models, per-model max price, date & ignore.txt
        │  REST API (:8080) + UDP Auto-Discovery (:8888)
        ▼
[ ESP32 over Wi-Fi ] ──► Displays deal details or animated radar sweep on SSD1306 OLED
``

### Key Features:
* **Category Feed Scraping:** Scans the newest all-Russia category feed (`s=104&localPriority=1`) page by page while listings are still from today, and matches titles against all target models locally. City restriction is optional and disabled by default.
* **Anti-Bot & Human Behavior Simulation:** Uses `go-rod/stealth`, variable-speed scrolling and a persistent browser session. On Avito's "Проблема с IP" screen the scan stops immediately and backs off exponentially (no refresh attempts), since this block is network-level and cannot be bypassed from the browser.
* **Today-Only Filter:** Triggers strictly on listings posted today (calendar day, Saratov time UTC+4). `"24 часа назад"` is not treated as today.
* **Flexible Configuration (`config.json`):** Supports unlimited target models with individual maximum price ceilings, custom category slugs, and stop-words filtering (reloaded dynamically every cycle).
* **Dynamic Blacklist (`ignore.txt`):** Ignore unwanted listing IDs without restarting the server (edit the file directly or call `GET /ignore?id=...`).
* **UDP Auto-Discovery:** ESP32 automatically detects your PC's local IP address on the network, even if your router reassigns it via DHCP.
* **Animated OLED UI:** Displays a live sweeping radar animation with a countdown timer while scanning, switching to a high-contrast price and title card when a deal is found.

---

## 🔌 Wiring Diagram (ESP32 + OLED SSD1306 I2C)

| SSD1306 Pin | ESP32 Pin | Description |
| :--- | :--- | :--- |
| **GND** | **GND** | Ground |
| **VCC** | **3V3** | 3.3V Power |
| **SCL** | **GPIO 22** | I2C Clock |
| **SDA** | **GPIO 21** | I2C Data |

---

## ⚙️ Configuration Guide (`config.json`)

1. Copy `config.example.json` and rename it to `config.json`:
   ``bash
   cp config.example.json config.json
   ``
2. Edit `config.json` to match your needs (changes are reloaded automatically on every scan cycle without restarting the server):

``json
{
  "city": "rossiya/tovary_dlya_kompyutera/komplektuyuschie/videokarty-ASgBAgICAkTGB~pm7gmmZw",
  "city_slug": "",
  "min_price": 10000,
  "cycle_wait_min_sec": 90,
  "cycle_wait_max_sec": 180,
  "block_cooldown_min_sec": 600,
  "block_cooldown_max_sec": 1800,
  "max_pages": 2,
  "display_slot_sec": 45,
  "stop_words": [
    "нерабоч",
    "на запчасти",
    "артефакт",
    "коробка",
    "куплю"
  ],
  "targets": [
    { "query": "rx 6600", "max_price": 16000 },
    { "query": "rtx 4060", "max_price": 25000 }
  ]
}
``

* **"city"**: City slug or full category path from the Avito URL.
* **"city"**: Full category path. `"rossiya/..."` — all Russia (default).
* **"city_slug"**: Optional city prefix filter, e.g. `"/saratov/"`. Leave `""` to search all Russia with no geographic filter.
* **"cities"** (optional): List of `{path, slug}` feeds to restrict search to specific cities. Empty/absent = all Russia. With several entries, one city is scanned per cycle (round-robin); `"scan_all_cities": true` scans all of them in one cycle (more requests, higher ban risk).
* **"cycle_wait_min_sec" / "cycle_wait_max_sec"**: Random pause between cycles (default 90–180 s). Raising it reduces the chance of "Проблема с IP" but slows the scan. `"long_break_every"` enables an extra break, `0` = disabled.
* **"block_cooldown_min_sec" / "block_cooldown_max_sec"**: Random pause after an Avito IP block (default 600–1800 s). Consecutive blocks multiply this pause by 2, 4, then 8 (capped at 2 h); three clean cycles reset the multiplier. The state is saved to `block_state.json` (gitignored), so restarting the app does not reset the cooldown — do not delete this file while Avito is blocking.
* **"max_pages"**: How many feed pages (`&p=2`, `&p=3`, …) to walk while listings are still from today.
* **"display_slot_sec"**: How long each deal stays on the OLED (minimum 30 s — ESP32 polls every 30 s). A deal expires automatically, so a missed poll cannot show stale data.
* **"min_price"**: Global minimum price threshold (in RUB) to filter out empty boxes, cables, or broken parts.
* **"stop_words"**: Case-insensitive list of forbidden substrings checked against both title and snippet description.
* **"targets"**: List of models ("query"), each with its own maximum price ceiling ("max_price"). Longer model names take priority automatically (e.g., "rtx 3070 ti" overrides "rtx 3070").

---

## 🚀 Setup & Installation

### 1. Backend Server (Go)
Make sure you have **Go 1.22+** and **Google Chrome / Chromium** installed.

1. Clone the repository:
   ``bash
   git clone https://github.com/k33pcry/esp32-avito-pars.git
   cd esp32-avito-pars
   ``
2. Create your local `config.json` from `config.example.json` and an empty `ignore.txt`.
3. Install dependencies and build the executable:
   ``bash
   go mod tidy
   go build -ldflags="-s -w" -o avito-radar.exe
   ``
4. Allow ports `8080 (TCP)` and `8888 (UDP)` in Windows Firewall for private networks:
   ``powershell
   netsh advfirewall firewall add rule name="Go Avito HTTP 8080" dir=in action=allow protocol=TCP localport=8080
   netsh advfirewall firewall add rule name="Go Avito UDP 8888" dir=in action=allow protocol=UDP localport=8888
   ``
5. Run `avito-radar.exe`.

### 2. ESP32 Firmware (Arduino IDE)
1. Install the required libraries via Arduino Library Manager:
   * `Adafruit SSD1306`
   * `Adafruit GFX Library` (including `Adafruit BusIO`)
   * `ArduinoJson`
2. Open `firmware/esp-32-pars.ino`, set your 2.4 GHz Wi-Fi `ssid` and `password`, and upload it to your ESP32 board.
