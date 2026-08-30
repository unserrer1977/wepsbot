package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "github.com/mattn/go-sqlite3" // SQLite driver for whatsmeow session
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// ─── Global State ────────────────────────────────────────────────────────────

var (
	client    *whatsmeow.Client
	qrMutex   sync.Mutex
	currentQR string
	connected bool
	apiKey    string
	bot       *MessageHandler
	storage   *Storage
)

// ─── Main ────────────────────────────────────────────────────────────────────

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	// API key for HTTP endpoints
	apiKey = os.Getenv("API_KEY")
	if apiKey == "" {
		log.Println("WARNING: API_KEY not set — API endpoints are unauthenticated")
	}

	// Initialize PostgreSQL storage
	if databaseURL := os.Getenv("DATABASE_URL"); databaseURL != "" {
		s, err := NewStorage(databaseURL)
		if err != nil {
			log.Printf("WARNING: Failed to connect to database: %v — storage disabled", err)
		} else {
			storage = s
			log.Println("Connected to PostgreSQL database")
		}
	} else {
		log.Println("WARNING: DATABASE_URL not set — storage disabled")
	}

	// Initialize LLM classifier
	classifier := NewClassifier(
		os.Getenv("LLM_API_KEY"),
		os.Getenv("LLM_BASE_URL"),
		os.Getenv("LLM_MODEL"),
	)
	if classifier.apiKey == "" {
		log.Println("WARNING: LLM_API_KEY not set — messages will default to 'note' category")
	} else {
		log.Printf("Classifier using model: %s via %s", classifier.model, classifier.baseURL)
	}

	// Parse allowed senders
	allowedSenders := parseAllowedSenders(os.Getenv("ALLOWED_SENDERS"))
	if len(allowedSenders) == 0 {
		log.Println("WARNING: ALLOWED_SENDERS not set — bot will accept messages from anyone")
	} else {
		log.Printf("Allowed senders: %v", allowedSenders)
	}

	// WhatsApp session storage (SQLite on volume — same proven pattern as whatsmeow-railway)
	dataDir := os.Getenv("DATA_DIR")
	if dataDir == "" {
		dataDir = "/data"
	}
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		log.Fatalf("Failed to create data dir %s: %v", dataDir, err)
	}

	dbPath := filepath.Join(dataDir, "whatsmeow.db")
	log.Printf("Using session database at: %s", dbPath)

	container, err := sqlstore.New(
		context.Background(),
		"sqlite3",
		fmt.Sprintf("file:%s?_foreign_keys=on", dbPath),
		waLog.Stdout("db", "INFO", true),
	)
	if err != nil {
		log.Fatalf("Failed to create session store: %v", err)
	}

	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		log.Fatalf("Failed to get device: %v", err)
	}

	client = whatsmeow.NewClient(deviceStore, waLog.Stdout("client", "INFO", true))

	// Initialize bot handler (wires together WhatsApp client, storage, classifier)
	bot = NewMessageHandler(client, storage, classifier, allowedSenders)
	client.AddEventHandler(eventHandler)

	// Connect to WhatsApp in background (auto-reconnect + QR pairing loop)
	go connectLoop()

	// HTTP server
	mux := http.NewServeMux()
	mux.HandleFunc("/health", healthHandler)
	mux.HandleFunc("/qr", qrHandler)
	mux.HandleFunc("/status", statusHandler)
	mux.HandleFunc("/api/items", authMiddleware(itemsHandler))
	mux.HandleFunc("/", rootHandler)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      mux,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 60 * time.Second,
	}

	// Graceful shutdown
	go func() {
		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
		<-sigChan
		log.Println("Shutting down...")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
		if client != nil && client.IsConnected() {
			client.Disconnect()
		}
		os.Exit(0)
	}()

	log.Printf("WEPSBot HTTP server starting on :%s", port)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("Server error: %v", err)
	}
}

// ─── Event Handler ────────────────────────────────────────────────────────────

func eventHandler(evt any) {
	switch v := evt.(type) {
	case *events.PairSuccess:
		qrMutex.Lock()
		currentQR = ""
		connected = true
		qrMutex.Unlock()
		log.Printf("Paired successfully! Phone: %s, ID: %s", v.ID.String(), v.ID.User)
	case *events.Connected:
		qrMutex.Lock()
		connected = true
		qrMutex.Unlock()
		log.Println("Connected to WhatsApp!")
	case *events.Disconnected:
		qrMutex.Lock()
		connected = false
		qrMutex.Unlock()
		log.Println("Disconnected from WhatsApp — will auto-reconnect")
	case *events.Message:
		if bot != nil {
			if err := bot.Handle(v); err != nil {
				log.Printf("Error handling message: %v", err)
			}
		}
	}
}

// ─── Connection Loop (QR pairing + auto-reconnect) ────────────────────────────

func connectLoop() {
	for {
		if client.Store.ID != nil {
			// Already paired — maintain connection
			if !client.IsConnected() {
				log.Println("Session found, connecting to WhatsApp...")
				err := client.Connect()
				if err != nil {
					log.Printf("Failed to connect: %v — retrying in 5s", err)
					time.Sleep(5 * time.Second)
					continue
				}
			}
			time.Sleep(5 * time.Second)
			continue
		}

		// Not paired — generate QR codes
		if client.IsConnected() {
			client.Disconnect()
		}

		log.Println("No session found. Generating QR code for pairing...")
		qrChan, err := client.GetQRChannel(context.Background())
		if err != nil {
			log.Printf("Failed to get QR channel: %v — retrying in 3s", err)
			client.Disconnect()
			time.Sleep(3 * time.Second)
			continue
		}

		qrDone := make(chan bool, 1)
		go func() {
			for evt := range qrChan {
				if evt.Event == "code" {
					qrMutex.Lock()
					currentQR = evt.Code
					qrMutex.Unlock()
					log.Printf("QR CODE: %s", evt.Code)
				} else {
					log.Printf("QR channel event: %s", evt.Event)
					if evt.Event == "timeout" || evt.Event == "error" {
						qrDone <- true
						return
					}
				}
			}
			qrDone <- true
		}()

		if err := client.Connect(); err != nil {
			log.Printf("Failed to connect for QR: %v — retrying in 5s", err)
			time.Sleep(5 * time.Second)
			continue
		}

		<-qrDone

		if client.Store.ID != nil {
			log.Println("Paired! Switching to connected mode.")
			qrMutex.Lock()
			currentQR = ""
			qrMutex.Unlock()
			continue
		}

		log.Println("QR timed out. Reconnecting to generate fresh codes...")
		client.Disconnect()
		qrMutex.Lock()
		currentQR = ""
		qrMutex.Unlock()
		time.Sleep(2 * time.Second)
	}
}

// ─── HTTP Handlers ────────────────────────────────────────────────────────────

func healthHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"status":  "ok",
		"service": "wepsbot",
	})
}

func qrHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	qrMutex.Lock()
	qr := currentQR
	conn := connected
	qrMutex.Unlock()
	json.NewEncoder(w).Encode(map[string]any{
		"qr":        qr,
		"connected": conn,
	})
}

func statusHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	qrMutex.Lock()
	conn := connected
	qrMutex.Unlock()
	phone := ""
	if client != nil && client.Store.ID != nil {
		phone = client.Store.ID.User
	}
	json.NewEncoder(w).Encode(map[string]any{
		"connected": conn,
		"phone":     phone,
	})
}

func itemsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if storage == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "database not configured"})
		return
	}

	category := r.URL.Query().Get("category")
	q := r.URL.Query().Get("q")

	var items []Item
	var err error

	if q != "" {
		items, err = storage.SearchItems(q)
	} else if category != "" {
		items, err = storage.ListItems(category, 50)
	} else {
		items, err = storage.ListItems("", 50)
	}

	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	if items == nil {
		items = []Item{}
	}

	json.NewEncoder(w).Encode(map[string]any{
		"items": items,
		"count": len(items),
	})
}

func rootHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"service":   "WEPSBot",
		"connected": connected,
		"endpoints": map[string][]string{
			"public": {"/health", "/qr", "/status"},
			"api":    {"/api/items?category=todo", "/api/items?q=search"},
		},
		"auth": apiKey != "",
	})
}

// ─── Auth Middleware ──────────────────────────────────────────────────────────

func authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if apiKey != "" {
			provided := r.Header.Get("X-API-Key")
			if provided == "" {
				auth := r.Header.Get("Authorization")
				if strings.HasPrefix(auth, "Bearer ") {
					provided = strings.TrimPrefix(auth, "Bearer ")
				}
			}
			if subtle.ConstantTimeCompare([]byte(provided), []byte(apiKey)) != 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
				return
			}
		}
		next(w, r)
	}
}

// ─── Helpers ──────────────────────────────────────────────────────────────────

func isConnected() bool {
	qrMutex.Lock()
	defer qrMutex.Unlock()
	return connected
}

func parseAllowedSenders(s string) []string {
	if s == "" {
		return nil
	}
	var result []string
	for _, part := range strings.Split(s, ",") {
		cleaned := strings.TrimSpace(part)
		cleaned = strings.TrimPrefix(cleaned, "+")
		if cleaned != "" {
			result = append(result, cleaned)
		}
	}
	return result
}
