#include <WiFi.h>
#include <WiFiUdp.h>
#include <HTTPClient.h>
#include <ArduinoJson.h>
#include <Wire.h>
#include <Adafruit_GFX.h>
#include <Adafruit_SSD1306.h>
#include <math.h>

// SSD1306 OLED display configuration (128x64, I2C address 0x3C)
#define SCREEN_WIDTH 128
#define SCREEN_HEIGHT 64
Adafruit_SSD1306 display(SCREEN_WIDTH, SCREEN_HEIGHT, &Wire, -1);

// Wi-Fi credentials
const char* ssid = "YOUR_WIFI_NAME";
const char* password = "YOUR_WIFI_PASSWORD";

// Initial PC IP address (auto-updated via UDP discovery if DHCP reassigns it)
String serverIP = "192.168.0.100";
WiFiUDP udp;

void connectWiFi() {
  display.clearDisplay();
  display.setTextSize(1);
  display.setCursor(0, 0);
  display.println("Connecting WiFi...");
  display.display();

  WiFi.disconnect(true);
  delay(100);
  WiFi.mode(WIFI_STA);
  WiFi.setSleep(false); // Disable Wi-Fi modem sleep for stable HTTP requests
  WiFi.begin(ssid, password);

  unsigned long startAttemptTime = millis();

  while (WiFi.status() != WL_CONNECTED) {
    delay(500);
    if (millis() - startAttemptTime > 5000) {
      display.clearDisplay();
      display.setCursor(0, 0);
      display.println("Connecting WiFi...");
      display.setCursor(0, 16);
      display.println("Taking too long!");
      display.print("Error code: ");
      display.println(WiFi.status());
      display.println("Check 2.4 GHz WiFi");
      display.display();
    }
  }

  display.clearDisplay();
  display.setCursor(0, 0);
  display.println("WiFi connected!");
  display.print("ESP IP: ");
  display.println(WiFi.localIP());
  display.println("Searching server...");
  display.display();
  delay(1000);
}

// Auto-discover the current local IP of the PC server via UDP broadcast
bool findServerIP() {
  display.clearDisplay();
  display.setTextSize(1);
  display.setCursor(0, 0);
  display.println("Searching PC IP...");
  display.display();

  udp.begin(8888);
  IPAddress broadcastIP(255, 255, 255, 255);

  for (int attempt = 0; attempt < 3; attempt++) {
    udp.beginPacket(broadcastIP, 8888);
    udp.print("FIND_AVITO_SERVER");
    udp.endPacket();

    unsigned long start = millis();
    while (millis() - start < 1000) {
      int packetSize = udp.parsePacket();
      if (packetSize > 0) {
        String reply = udp.readString();
        reply.trim();
        if (reply == "AVITO_SERVER_HERE") {
          serverIP = udp.remoteIP().toString();
          udp.stop();
          return true;
        }
      }
    }
  }
  udp.stop();
  return false;
}

// Smooth radar sweep & expanding pulse animation while waiting between checks
void playRadarIdleAnimation(unsigned long durationMs) {
  unsigned long start = millis();
  int frame = 0;

  while (millis() - start < durationMs) {
    display.clearDisplay();

    // Header
    display.setTextSize(1);
    display.setCursor(0, 0);
    display.println("AVITO RADAR [ACTIVE]");
    display.drawLine(0, 10, 127, 10, SSD1306_WHITE);

    // Radar center on the left side
    int cx = 28;
    int cy = 38;
    int maxR = 22;

    // Static outer ring and crosshairs
    display.drawCircle(cx, cy, maxR, SSD1306_WHITE);
    display.drawCircle(cx, cy, maxR / 2, SSD1306_WHITE);
    display.drawLine(cx - maxR, cy, cx + maxR, cy, SSD1306_WHITE);
    display.drawLine(cx, cy - maxR, cx, cy + maxR, SSD1306_WHITE);

    // Expanding pulse wave
    int pulseR = (frame * 2) % maxR;
    if (pulseR > 2) {
      display.drawCircle(cx, cy, pulseR, SSD1306_WHITE);
    }

    // Rotating radar sweep beam
    float angle = (frame * 12) * 3.14159 / 180.0;
    int x2 = cx + cos(angle) * maxR;
    int y2 = cy + sin(angle) * maxR;
    display.drawLine(cx, cy, x2, y2, SSD1306_WHITE);

    // Animated "Search." -> "Search.." -> "Search..."
    display.setCursor(58, 20);
    display.print("Search");
    int dots = ((frame / 6) % 3) + 1;
    for (int d = 0; d < dots; d++) {
      display.print(".");
    }

    display.setCursor(58, 34);
    display.println("No deals yet");

    // Countdown timer to next server poll
    unsigned long remainingSec = (durationMs - (millis() - start)) / 1000;
    display.setCursor(58, 48);
    display.print("Next: ");
    display.print(remainingSec);
    display.print("s");

    display.display();
    frame++;
    delay(60); // ~16 FPS smooth animation
  }
}

void setup() {
  Serial.begin(115200);

  if (!display.begin(SSD1306_SWITCHCAPVCC, 0x3C)) {
    Serial.println("SSD1306 allocation failed");
    for (;;);
  }

  display.setTextColor(SSD1306_WHITE);
  connectWiFi();
  findServerIP();
}

void loop() {
  if (WiFi.status() != WL_CONNECTED) {
    connectWiFi();
  }

  HTTPClient http;
  http.setReuse(false);    // Prevent Keep-Alive hangs and -11 timeout errors
  http.setTimeout(10000);  // 10-second response timeout
  
  String url = "http://" + serverIP + ":8080/rx6600";
  http.begin(url);
  int httpCode = http.GET();

  // If server is unreachable at the cached IP, trigger UDP auto-discovery
  if (httpCode <= 0) {
    http.end();
    if (findServerIP()) {
      url = "http://" + serverIP + ":8080/rx6600";
      http.begin(url);
      httpCode = http.GET();
    }
  }

  if (httpCode == 200) {
    String payload = http.getString();
    JsonDocument doc;
    DeserializationError error = deserializeJson(doc, payload);

    if (!error) {
      bool found = doc["found"];
      if (found) {
        int price = doc["price"];
        const char* title = doc["title"] | "No title";
        const char* id = doc["id"] | "-";

        display.clearDisplay();
        display.setCursor(0, 0);

        // Display price in large font
        display.setTextSize(2);
        display.print(price);
        display.println(" RUB");

        // Display item title and listing ID in small font
        display.setTextSize(1);
        display.println("----------------");
        display.println(title);
        display.print("ID: ");
        display.println(id);
        display.display();

        http.end();
        delay(30000); // Keep deal visible for 30 seconds before next poll
        return;
      } else {
        http.end();
        // Play radar sweep animation for 30 seconds while waiting for deals
        playRadarIdleAnimation(30000);
        return;
      }
    } else {
      display.clearDisplay();
      display.setCursor(0, 0);
      display.setTextSize(1);
      display.println("JSON parse error!");
      display.display();
    }
  } else {
    display.clearDisplay();
    display.setCursor(0, 0);
    display.setTextSize(1);
    display.println("Server offline!");
    display.print("HTTP code: ");
    display.println(httpCode);
    display.print("Last IP: ");
    display.println(serverIP);
    display.println("Check Firewall/PC");
    display.display();
  }

  http.end();
  delay(30000);
}
