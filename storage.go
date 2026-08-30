package main

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// ─── Storage ──────────────────────────────────────────────────────────────────

type Item struct {
	ID            int        `json:"id"`
	Category      string     `json:"category"`
	Title         string     `json:"title"`
	Body          string     `json:"body"`
	Tags          []string   `json:"tags"`
	DueDate       *time.Time `json:"due_date"`
	RawMessage    string     `json:"raw_message"`
	SenderPhone   string     `json:"sender_phone"`
	WhatsAppMsgID string     `json:"whatsapp_message_id"`
	CreatedAt     time.Time  `json:"created_at"`
	Completed     bool       `json:"completed"`
}

type Storage struct {
	db *sql.DB
}

func NewStorage(databaseURL string) (*Storage, error) {
	db, err := sql.Open("postgres", databaseURL)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("ping database: %w", err)
	}

	s := &Storage{db: db}
	if err := s.init(); err != nil {
		return nil, fmt.Errorf("init schema: %w", err)
	}
	return s, nil
}

func (s *Storage) init() error {
	_, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS items (
			id SERIAL PRIMARY KEY,
			category VARCHAR(20) NOT NULL,
			title TEXT NOT NULL,
			body TEXT,
			tags TEXT[] DEFAULT '{}',
			due_date DATE,
			raw_message TEXT NOT NULL,
			sender_phone VARCHAR(20),
			whatsapp_message_id VARCHAR(100),
			created_at TIMESTAMPTZ DEFAULT NOW(),
			updated_at TIMESTAMPTZ DEFAULT NOW(),
			completed BOOLEAN DEFAULT FALSE,
			archived BOOLEAN DEFAULT FALSE
		);
		CREATE INDEX IF NOT EXISTS idx_items_category ON items(category);
		CREATE INDEX IF NOT EXISTS idx_items_created ON items(created_at DESC);
		CREATE INDEX IF NOT EXISTS idx_items_tags ON items USING GIN(tags);
	`)
	return err
}

func (s *Storage) SaveItem(item Item) (int, error) {
	tags := item.Tags
	if tags == nil {
		tags = []string{}
	}

	var id int
	err := s.db.QueryRow(`
		INSERT INTO items (category, title, body, tags, due_date, raw_message, sender_phone, whatsapp_message_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id
	`, item.Category, item.Title, item.Body, pq.Array(tags), item.DueDate,
		item.RawMessage, item.SenderPhone, item.WhatsAppMsgID).Scan(&id)
	return id, err
}

func (s *Storage) ListItems(category string, limit int) ([]Item, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	var rows *sql.Rows
	var err error

	if category == "" {
		rows, err = s.db.Query(`
			SELECT id, category, title, body, tags, due_date, raw_message,
			       sender_phone, whatsapp_message_id, created_at, completed
			FROM items WHERE archived = FALSE
			ORDER BY created_at DESC LIMIT $1
		`, limit)
	} else {
		rows, err = s.db.Query(`
			SELECT id, category, title, body, tags, due_date, raw_message,
			       sender_phone, whatsapp_message_id, created_at, completed
			FROM items WHERE category = $1 AND archived = FALSE
			ORDER BY created_at DESC LIMIT $2
		`, category, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanItems(rows)
}

func (s *Storage) SearchItems(query string) ([]Item, error) {
	rows, err := s.db.Query(`
		SELECT id, category, title, body, tags, due_date, raw_message,
		       sender_phone, whatsapp_message_id, created_at, completed
		FROM items WHERE archived = FALSE
		AND (title ILIKE '%' || $1 || '%' OR body ILIKE '%' || $1 || '%')
		ORDER BY created_at DESC LIMIT 50
	`, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanItems(rows)
}

func (s *Storage) CompleteItem(id int) error {
	result, err := s.db.Exec(`UPDATE items SET completed = TRUE, updated_at = NOW() WHERE id = $1 AND archived = FALSE`, id)
	if err != nil {
		return err
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("item #%d not found", id)
	}
	return nil
}

func (s *Storage) DeleteItem(id int) error {
	result, err := s.db.Exec(`UPDATE items SET archived = TRUE, updated_at = NOW() WHERE id = $1`, id)
	if err != nil {
		return err
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("item #%d not found", id)
	}
	return nil
}

// ─── Helpers ──────────────────────────────────────────────────────────────────

func scanItems(rows *sql.Rows) ([]Item, error) {
	var items []Item
	for rows.Next() {
		var item Item
		var tags []string
		err := rows.Scan(
			&item.ID, &item.Category, &item.Title, &item.Body,
			pq.Array(&tags), &item.DueDate, &item.RawMessage,
			&item.SenderPhone, &item.WhatsAppMsgID, &item.CreatedAt,
			&item.Completed,
		)
		if err != nil {
			return nil, err
		}
		item.Tags = tags
		items = append(items, item)
	}
	return items, rows.Err()
}
