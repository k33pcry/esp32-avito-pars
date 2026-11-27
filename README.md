# 📡 ESP32 Avito Radar

A desktop IoT monitor for tracking fresh deals on Avito, built with **ESP32**, an **SSD1306** OLED display, and a **Go** backend parser.

The system continuously monitors new listings matching your target models and budget, filters out irrelevant items (other cities, broken hardware, blacklisted IDs), and displays the price, title, and listing ID right on your desk.

---

## 🏗 Architecture

``text
[ Avito (Fresh Listings) ]
        │  Browser automation via Chromium (go-rod)
        ▼
[ Local PC Server (Go + Fiber v3) ] ──► Filters by city, price, stop-words & ignore.txt
        │  REST API (:8080) + UDP Auto-Discovery (:8888)
        ▼
[ ESP32 over Wi-Fi ] ──► Displays price, transliterated title & ID on SSD1306 OLED
``

### Key Features:
* **Fresh-First Sniper Mode (`s=104`):** Tracks only the newest listings as soon as they appear.
* **Flexible Configuration (`config.json`):** Supports multiple search queries with individual maximum price limits per model, custom city/category paths, and stop-words filtering.
* **Dynamic Blacklist (`ignore.txt`):** Ignore unwanted listing IDs without restarting the server (edit the file directly or call `GET /ignore?id=...`).
* **UDP Auto-Discovery:** ESP32 automatically detects your PC's local IP address on the network, even if your router reassigns it via DHCP.
* **Auto Process Cleanup:** Automatically terminates lingering parser browser instances on startup without closing your personal Chrome windows.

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
  "city": "moskva/tovary_dlya_kompyutera/komplektuyuschie/videokarty-ASgBAgICAkTGB~pm7gmmZw",
  "city_slug": "/moskva/",
  "min_price": 10000,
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

* **"city"**: City slug or full category path from the Avito URL (e.g., "saratov" for whole city search or "saratov/telefony" for a specific category).
* **"city_slug"**: Prefix used to strictly verify that the listing belongs to your city (e.g., "/saratov/"). Prevents cross-region delivery ads from slipping through.
* **"min_price"**: Global minimum price threshold (in RUB) to filter out empty boxes, cables, or broken parts.
* **"stop_words"**: Case-insensitive list of forbidden substrings. If any word appears in the title or snippet description, the listing is skipped.
* **"targets"**: List of search queries ("query"), each with its own maximum price ceiling ("max_price").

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
