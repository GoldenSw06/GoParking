package main

import (
	"database/sql"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	_ "modernc.org/sqlite" // CGO шаардлагагүй SQLite driver
)

// Constants
const (
	DBPath           = "BaritechDB.db"
	SnapshotDir      = "snapshots"
	EntryCameraIP    = "192.168.0.218"
	ExitCameraIP     = "192.168.0.219"
	CameraUsername   = "admin"
	CameraPassword   = "Baritech123$%"
	DuplicateTimeout = 30 // seconds
	ServerPort       = ":7080"
)

// Data structures
type ParkingEvent struct {
	ID              int        `json:"id"`
	Plate           string     `json:"plate"`
	EntryTime       time.Time  `json:"entry_time"`
	ExitTime        *time.Time `json:"exit_time,omitempty"`
	DurationMinutes *int       `json:"duration_minutes,omitempty"`
	Fee             int        `json:"fee"`
	Paid            bool       `json:"paid"`
	Discount        int        `json:"discount"`
	IsNightTariff   bool       `json:"is_night_tariff"`
	ImagePath       string     `json:"image_path"`
}

type User struct {
	ID       int    `json:"id"`
	Username string `json:"username"`
	Password string `json:"password"`
}

type Settings struct {
	BasePrice            int    `json:"base_price"`
	FreeMinutes          int    `json:"free_minutes"`
	NightStart           string `json:"night_start"`
	NightEnd             string `json:"night_end"`
	NightPrice           int    `json:"night_price"`
	IsNightTariffEnabled bool   `json:"is_night_tariff_enabled"`
}

type LoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// Global variables
var (
	db           *sql.DB
	recentPlates = sync.Map{}
	logs         []string
	logMutex     sync.RWMutex
)

// Database initialization
func initDB() error {
	var err error
	// modernc.org/sqlite driver-ийн хувьд connection string
	db, err = sql.Open("sqlite", DBPath)
	if err != nil {
		return fmt.Errorf("database open failed: %w", err)
	}

	// Test connection
	if err := db.Ping(); err != nil {
		return fmt.Errorf("database ping failed: %w", err)
	}

	// Create tables
	tables := []string{
		`CREATE TABLE IF NOT EXISTS users (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			username TEXT UNIQUE NOT NULL,
			password TEXT NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS parking_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			plate TEXT NOT NULL,
			entry_time DATETIME NOT NULL,
			exit_time DATETIME,
			duration_minutes INTEGER,
			fee INTEGER DEFAULT 0,
			paid INTEGER DEFAULT 0,
			discount INTEGER DEFAULT 0,
			is_night_tariff INTEGER DEFAULT 0,
			image_path TEXT DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS settings (
			id INTEGER PRIMARY KEY DEFAULT 1,
			base_price INTEGER DEFAULT 2000,
			free_minutes INTEGER DEFAULT 15,
			night_start TEXT DEFAULT '22:00',
			night_end TEXT DEFAULT '06:00',
			night_price INTEGER DEFAULT 5000,
			is_night_tariff_enabled INTEGER DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_parking_events_plate ON parking_events(plate)`,
		`CREATE INDEX IF NOT EXISTS idx_parking_events_entry ON parking_events(entry_time)`,
	}

	for _, table := range tables {
		if _, err := db.Exec(table); err != nil {
			return fmt.Errorf("create table failed: %w", err)
		}
	}

	// Insert default data
	var userCount int
	db.QueryRow("SELECT COUNT(*) FROM users").Scan(&userCount)
	if userCount == 0 {
		_, err := db.Exec("INSERT INTO users (username, password) VALUES (?, ?)", "admin", "admin123")
		if err != nil {
			return fmt.Errorf("insert default user failed: %w", err)
		}
		logMessage("✅ Default user created: admin/admin123")
	}

	var settingsCount int
	db.QueryRow("SELECT COUNT(*) FROM settings").Scan(&settingsCount)
	if settingsCount == 0 {
		_, err := db.Exec(`INSERT INTO settings (base_price, free_minutes, night_start, night_end, night_price, is_night_tariff_enabled) 
						  VALUES (2000, 15, '22:00', '06:00', 5000, 0)`)
		if err != nil {
			return fmt.Errorf("insert default settings failed: %w", err)
		}
		logMessage("✅ Default settings created")
	}

	return nil
}

// Utility functions
func logMessage(msg string) {
	timestamp := time.Now().Format("15:04:05")
	logEntry := fmt.Sprintf("%s — %s", timestamp, msg)

	logMutex.Lock()
	logs = append(logs, logEntry)
	if len(logs) > 100 {
		logs = logs[1:] // Keep only last 100 logs
	}
	logMutex.Unlock()

	fmt.Println(logEntry)
}

func captureSnapshot(cameraIP, plate string) string {
	if cameraIP == "" || plate == "" {
		return ""
	}

	timestamp := time.Now().Format("20060102_150405")
	cleanPlate := strings.ReplaceAll(strings.ReplaceAll(plate, " ", "_"), "/", "_")
	filename := fmt.Sprintf("%s_%s.jpg", cleanPlate, timestamp)
	path := filepath.Join(SnapshotDir, filename)

	snapshotURL := fmt.Sprintf("http://%s/cgi-bin/snapshot.cgi", cameraIP)

	client := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequest("GET", snapshotURL, nil)
	if err != nil {
		logMessage(fmt.Sprintf("⛔ Snapshot request error: %v", err))
		return ""
	}

	req.SetBasicAuth(CameraUsername, CameraPassword)
	resp, err := client.Do(req)
	if err != nil {
		logMessage(fmt.Sprintf("⛔ Snapshot connection error: %v", err))
		return ""
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		logMessage(fmt.Sprintf("⛔ Snapshot failed: status %d", resp.StatusCode))
		return ""
	}

	file, err := os.Create(path)
	if err != nil {
		logMessage(fmt.Sprintf("⛔ File create error: %v", err))
		return ""
	}
	defer file.Close()

	_, err = io.Copy(file, resp.Body)
	if err != nil {
		logMessage(fmt.Sprintf("⛔ File write error: %v", err))
		os.Remove(path) // Clean up failed file
		return ""
	}

	logMessage(fmt.Sprintf("📸 Snapshot saved: %s", filename))
	return path
}

func openGate(cameraIP string) {
	if cameraIP == "" {
		logMessage("⛔ Camera IP is empty")
		return
	}

	client := &http.Client{Timeout: 10 * time.Second}

	// Turn relay ON
	urlOn := fmt.Sprintf("http://%s/cgi-bin/configManager.cgi?action=setConfig&AlarmOut[0].Mode=1", cameraIP)
	req, err := http.NewRequest("GET", urlOn, nil)
	if err != nil {
		logMessage(fmt.Sprintf("⛔ Relay ON request error: %v", err))
		return
	}

	req.SetBasicAuth(CameraUsername, CameraPassword)
	resp, err := client.Do(req)
	if err != nil {
		logMessage(fmt.Sprintf("⛔ Relay ON error: %v", err))
		return
	}
	resp.Body.Close()

	// Wait
	time.Sleep(1500 * time.Millisecond)

	// Turn relay OFF
	urlOff := fmt.Sprintf("http://%s/cgi-bin/configManager.cgi?action=setConfig&AlarmOut[0].Mode=0", cameraIP)
	req, err = http.NewRequest("GET", urlOff, nil)
	if err != nil {
		logMessage(fmt.Sprintf("⛔ Relay OFF request error: %v", err))
		return
	}

	req.SetBasicAuth(CameraUsername, CameraPassword)
	resp, err = client.Do(req)
	if err != nil {
		logMessage("⚠️ Relay OFF warning - gate should still work")
	} else {
		resp.Body.Close()
	}

	logMessage("✅ Gate operated successfully")
}

func findPlateNumber(data map[string]interface{}) string {
	// Multiple possible paths for plate number
	paths := [][]string{
		{"Plate", "PlateNumber"},
		{"PlateNumber"},
		{"plate"},
		{"plateNumber"},
		{"data", "Plate", "PlateNumber"},
	}

	for _, path := range paths {
		if plate := getNestedValue(data, path); plate != "" {
			return strings.TrimSpace(plate)
		}
	}

	// Recursive search as fallback
	return findPlateRecursive(data)
}

func getNestedValue(data map[string]interface{}, path []string) string {
	current := data
	for i, key := range path {
		if i == len(path)-1 {
			if value, ok := current[key].(string); ok {
				return value
			}
		} else {
			if next, ok := current[key].(map[string]interface{}); ok {
				current = next
			} else {
				return ""
			}
		}
	}
	return ""
}

func findPlateRecursive(data interface{}) string {
	switch v := data.(type) {
	case map[string]interface{}:
		for key, value := range v {
			lowerKey := strings.ToLower(key)
			if lowerKey == "platenumber" || lowerKey == "plate" {
				if str, ok := value.(string); ok && str != "" {
					return str
				}
			}
			if result := findPlateRecursive(value); result != "" {
				return result
			}
		}
	case []interface{}:
		for _, item := range v {
			if result := findPlateRecursive(item); result != "" {
				return result
			}
		}
	}
	return ""
}

func calculateFee(entryTimeStr string) (int, int, int, bool) {
	entryTime, err := time.Parse("2006-01-02 15:04:05", entryTimeStr)
	if err != nil {
		logMessage(fmt.Sprintf("⛔ Time parse error: %v", err))
		return 0, 0, 0, false
	}

	now := time.Now()
	duration := int(now.Sub(entryTime).Minutes())
	isNight := entryTime.Hour() >= 22 || entryTime.Hour() < 6

	settings := getSettings()
	if duration <= settings.FreeMinutes {
		return duration, 0, 0, isNight
	}

	chargeableMinutes := duration - settings.FreeMinutes
	hours := (chargeableMinutes + 59) / 60 // Ceiling division

	rate := settings.BasePrice
	if isNight && settings.IsNightTariffEnabled {
		rate = settings.NightPrice
	}

	fee := hours * rate
	return duration, fee, 0, isNight
}

func getSettings() Settings {
	var settings Settings
	err := db.QueryRow(`SELECT base_price, free_minutes, night_start, night_end, night_price, is_night_tariff_enabled 
					   FROM settings LIMIT 1`).Scan(
		&settings.BasePrice, &settings.FreeMinutes, &settings.NightStart,
		&settings.NightEnd, &settings.NightPrice, &settings.IsNightTariffEnabled)

	if err != nil {
		// Return defaults
		return Settings{
			BasePrice:            2000,
			FreeMinutes:          15,
			NightStart:           "22:00",
			NightEnd:             "06:00",
			NightPrice:           5000,
			IsNightTariffEnabled: false,
		}
	}
	return settings
}

func isDuplicate(plate string) bool {
	now := time.Now()
	if lastTime, exists := recentPlates.Load(plate); exists {
		if lastTimeTyped, ok := lastTime.(time.Time); ok {
			if now.Sub(lastTimeTyped).Seconds() < DuplicateTimeout {
				return true
			}
		}
	}
	recentPlates.Store(plate, now)
	return false
}

// HTTP Handlers
func handleEntry(c *gin.Context) {
	var data map[string]interface{}
	if err := c.ShouldBindJSON(&data); err != nil {
		logMessage(fmt.Sprintf("⛔ JSON parse error: %v", err))
		c.JSON(200, gin.H{"status": "error", "message": "Invalid JSON"})
		return
	}

	plate := findPlateNumber(data)
	if plate == "" {
		logMessage("⚠️ No plate number found in request")
		c.JSON(200, gin.H{"status": "no_plate"})
		return
	}

	if isDuplicate(plate) {
		logMessage(fmt.Sprintf("⚠️ Duplicate entry ignored: %s", plate))
		c.JSON(200, gin.H{"status": "duplicate"})
		return
	}

	// Check if already entered
	var count int
	err := db.QueryRow("SELECT COUNT(*) FROM parking_events WHERE plate=? AND exit_time IS NULL", plate).Scan(&count)
	if err != nil {
		logMessage(fmt.Sprintf("⛔ Database query error: %v", err))
		c.JSON(500, gin.H{"status": "error"})
		return
	}

	if count > 0 {
		logMessage(fmt.Sprintf("⚠️ %s already entered - not recording", plate))
		c.JSON(200, gin.H{"status": "already_entered"})
		return
	}

	// Insert new entry
	now := time.Now().Format("2006-01-02 15:04:05")
	imagePath := captureSnapshot(EntryCameraIP, plate)

	_, err = db.Exec(`INSERT INTO parking_events (plate, entry_time, fee, paid, discount, is_night_tariff, image_path)
					 VALUES (?, ?, 0, 0, 0, 0, ?)`, plate, now, imagePath)
	if err != nil {
		logMessage(fmt.Sprintf("⛔ Database insert error: %v", err))
		c.JSON(500, gin.H{"status": "error"})
		return
	}

	logMessage(fmt.Sprintf("🄹 %s entered parking", plate))

	// Open gate in background
	go func() {
		openGate(EntryCameraIP)
	}()

	c.JSON(200, gin.H{"status": "success", "plate": plate})
}

func handleExit(c *gin.Context) {
	var data map[string]interface{}
	if err := c.ShouldBindJSON(&data); err != nil {
		logMessage(fmt.Sprintf("⛔ JSON parse error: %v", err))
		c.JSON(200, gin.H{"status": "error"})
		return
	}

	plate := findPlateNumber(data)
	if plate == "" {
		logMessage("⚠️ No plate number found in exit request")
		c.JSON(200, gin.H{"status": "no_plate"})
		return
	}

	// Find active entry
	var recordID int
	var entryTime string
	err := db.QueryRow(`SELECT id, entry_time FROM parking_events 
					   WHERE plate=? AND exit_time IS NULL 
					   ORDER BY entry_time DESC LIMIT 1`, plate).Scan(&recordID, &entryTime)
	if err != nil {
		if err == sql.ErrNoRows {
			logMessage(fmt.Sprintf("⚠️ No active entry found for %s", plate))
			c.JSON(200, gin.H{"status": "not_found"})
			return
		}
		logMessage(fmt.Sprintf("⛔ Database query error: %v", err))
		c.JSON(500, gin.H{"status": "error"})
		return
	}

	// Calculate fee
	duration, fee, _, isNight := calculateFee(entryTime)
	now := time.Now().Format("2006-01-02 15:04:05")

	// Update exit
	_, err = db.Exec(`UPDATE parking_events 
					 SET exit_time=?, duration_minutes=?, fee=?, is_night_tariff=?, paid=1
					 WHERE id=?`, now, duration, fee, boolToInt(isNight), recordID)
	if err != nil {
		logMessage(fmt.Sprintf("⛔ Database update error: %v", err))
		c.JSON(500, gin.H{"status": "error"})
		return
	}

	logMessage(fmt.Sprintf("🚗 %s exited — %d min — %d₮", plate, duration, fee))

	// Open gate in background
	go func() {
		openGate(ExitCameraIP)
	}()

	c.JSON(200, gin.H{"status": "success", "plate": plate, "fee": fee, "duration": duration})
}

func getEvents(c *gin.Context) {
	rows, err := db.Query(`SELECT id, plate, entry_time, exit_time, duration_minutes, fee, paid, discount, is_night_tariff, image_path 
						   FROM parking_events ORDER BY id DESC LIMIT 50`)
	if err != nil {
		logMessage(fmt.Sprintf("⛔ Events query error: %v", err))
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()

	var events []ParkingEvent
	for rows.Next() {
		var event ParkingEvent
		var exitTime sql.NullTime
		var duration sql.NullInt64
		var paid, isNight int

		err := rows.Scan(&event.ID, &event.Plate, &event.EntryTime, &exitTime, &duration,
			&event.Fee, &paid, &event.Discount, &isNight, &event.ImagePath)
		if err != nil {
			logMessage(fmt.Sprintf("⛔ Row scan error: %v", err))
			continue
		}

		event.Paid = paid == 1
		event.IsNightTariff = isNight == 1

		if exitTime.Valid {
			event.ExitTime = &exitTime.Time
		}
		if duration.Valid {
			durationInt := int(duration.Int64)
			event.DurationMinutes = &durationInt
		}

		events = append(events, event)
	}

	c.JSON(200, events)
}

func handleLogin(c *gin.Context) {
	var req LoginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": "Invalid request format"})
		return
	}

	var user User
	err := db.QueryRow("SELECT id, username FROM users WHERE username=? AND password=?",
		req.Username, req.Password).Scan(&user.ID, &user.Username)
	if err != nil {
		if err == sql.ErrNoRows {
			c.JSON(401, gin.H{"error": "Invalid username or password"})
		} else {
			c.JSON(500, gin.H{"error": "Database error"})
		}
		return
	}

	logMessage(fmt.Sprintf("👤 User logged in: %s", user.Username))
	c.JSON(200, gin.H{"message": "Login successful", "user": user.Username})
}

func getSettingsHandler(c *gin.Context) {
	settings := getSettings()
	c.JSON(200, settings)
}

func updateSettingsHandler(c *gin.Context) {
	var settings Settings
	if err := c.ShouldBindJSON(&settings); err != nil {
		c.JSON(400, gin.H{"error": "Invalid settings format"})
		return
	}

	_, err := db.Exec("DELETE FROM settings")
	if err != nil {
		c.JSON(500, gin.H{"error": "Failed to clear settings"})
		return
	}

	_, err = db.Exec(`INSERT INTO settings (base_price, free_minutes, night_start, night_end, night_price, is_night_tariff_enabled)
					 VALUES (?, ?, ?, ?, ?, ?)`,
		settings.BasePrice, settings.FreeMinutes, settings.NightStart,
		settings.NightEnd, settings.NightPrice, boolToInt(settings.IsNightTariffEnabled))
	if err != nil {
		c.JSON(500, gin.H{"error": "Failed to save settings"})
		return
	}

	logMessage("⚙️ Settings updated successfully")
	c.JSON(200, gin.H{"message": "Settings saved successfully"})
}

func testRelay(c *gin.Context) {
	relayType := c.Param("type")
	switch relayType {
	case "entry":
		go openGate(EntryCameraIP)
		logMessage("🧪 Entry relay test initiated")
	case "exit":
		go openGate(ExitCameraIP)
		logMessage("🧪 Exit relay test initiated")
	default:
		c.JSON(400, gin.H{"error": "Invalid relay type. Use 'entry' or 'exit'"})
		return
	}

	c.JSON(200, gin.H{"message": "Relay test started", "type": relayType})
}

func getLogs(c *gin.Context) {
	logMutex.RLock()
	defer logMutex.RUnlock()

	// Return last 50 logs
	startIndex := 0
	if len(logs) > 50 {
		startIndex = len(logs) - 50
	}

	c.JSON(200, gin.H{"logs": logs[startIndex:]})
}

func getStats(c *gin.Context) {
	var totalVehicles, activeVehicles, totalRevenue int

	db.QueryRow("SELECT COUNT(*) FROM parking_events").Scan(&totalVehicles)
	db.QueryRow("SELECT COUNT(*) FROM parking_events WHERE exit_time IS NULL").Scan(&activeVehicles)
	db.QueryRow("SELECT COALESCE(SUM(fee), 0) FROM parking_events WHERE paid = 1").Scan(&totalRevenue)

	c.JSON(200, gin.H{
		"total_vehicles":  totalVehicles,
		"active_vehicles": activeVehicles,
		"total_revenue":   totalRevenue,
		"timestamp":       time.Now(),
	})
}

// Helper functions
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Cleanup routine for old entries in recentPlates
func cleanup() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for range ticker.C {
		now := time.Now()
		recentPlates.Range(func(key, value interface{}) bool {
			if lastTime, ok := value.(time.Time); ok {
				if now.Sub(lastTime).Minutes() > 5 {
					recentPlates.Delete(key)
				}
			}
			return true
		})
	}
}

func main() {
	// Create required directories
	if err := os.MkdirAll(SnapshotDir, os.ModePerm); err != nil {
		log.Fatal("Failed to create snapshots directory:", err)
	}

	// Initialize database
	if err := initDB(); err != nil {
		log.Fatal("Database initialization failed:", err)
	}
	defer db.Close()

	// Start cleanup routine
	go cleanup()

	// Setup Gin
	gin.SetMode(gin.ReleaseMode)
	r := gin.Default()

	// CORS middleware
	r.Use(func(c *gin.Context) {
		c.Header("Access-Control-Allow-Origin", "*")
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(204)
			return
		}
		c.Next()
	})

	// Camera webhook routes (ANPR notifications)
	r.POST("/NotificationInfo/TollgateInfo", handleEntry)
	r.POST("/NotificationInfo/TollgateExit", handleExit)

	// API routes
	api := r.Group("/api")
	{
		api.POST("/login", handleLogin)
		api.GET("/events", getEvents)
		api.GET("/settings", getSettingsHandler)
		api.PUT("/settings", updateSettingsHandler)
		api.POST("/test-relay/:type", testRelay)
		api.GET("/logs", getLogs)
		api.GET("/stats", getStats)
	}

	// Static files
	r.Static("/snapshots", "./"+SnapshotDir)

	// Health check
	r.GET("/health", func(c *gin.Context) {
		c.JSON(200, gin.H{
			"status":    "healthy",
			"timestamp": time.Now(),
			"version":   "1.0.0",
		})
	})

	// Root endpoint
	r.GET("/", func(c *gin.Context) {
		c.JSON(200, gin.H{
			"message": "🚗 Parking System API амжилттай ажиллаж байна!",
			"version": "1.0.0",
			"endpoints": map[string]string{
				"health":   "/health",
				"login":    "/api/login",
				"events":   "/api/events",
				"settings": "/api/settings",
				"logs":     "/api/logs",
				"stats":    "/api/stats",
			},
		})
	})

	logMessage("🚦 Parking System server starting on " + ServerPort)
	logMessage("📡 Camera entry webhook: /NotificationInfo/TollgateInfo")
	logMessage("📡 Camera exit webhook: /NotificationInfo/TollgateExit")
	logMessage("🌐 Health check: /health")
	logMessage("👤 Default login: admin/admin123")

	fmt.Printf("\n🚗 Parking System Server\n")
	fmt.Printf("   Port: %s\n", ServerPort)
	fmt.Printf("   Health: http://localhost%s/health\n", ServerPort)
	fmt.Printf("   API: http://localhost%s/api/\n", ServerPort)
	fmt.Printf("   Login: admin/admin123\n\n")

	if err := r.Run(ServerPort); err != nil {
		log.Fatal("Server failed to start:", err)
	}
}
