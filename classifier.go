package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// ─── Classifier ───────────────────────────────────────────────────────────────

type Classifier struct {
	apiKey  string
	baseURL string
	model   string
	client  *http.Client
}

type ClassificationResult struct {
	Category string     `json:"category"`
	Title    string     `json:"title"`
	Body     string     `json:"body"`
	Tags     []string   `json:"tags"`
	DueDate  *time.Time `json:"due_date"`
}

const systemPrompt = `You are WEPSBot, a personal assistant that classifies WhatsApp messages into categories.

Categories:
- todo: Tasks, action items, reminders, things to do
- job-role: Job postings, role descriptions, hiring info
- fund: Investment fund information, fund details, capital commitments
- note: General notes, information to keep, ideas, contacts
- read-later: Articles, links, documents, things to read later

Analyze the message and extract:
- category: One of the above (use the exact string value)
- title: A concise descriptive title (max 80 chars)
- body: The detailed content, cleaned up and formatted nicely
- tags: Up to 5 relevant tags as an array of lowercase strings (no # prefix)
- due_date: ISO date string (YYYY-MM-DD) if a deadline or date is mentioned, null otherwise

Respond ONLY with valid JSON. No markdown, no code fences, no explanation:
{"category":"todo","title":"Review Sarah's deck","body":"Review the SaaS pitch deck from Sarah before Friday","tags":["pitch","saas"],"due_date":null}`

func NewClassifier(apiKey, baseURL, model string) *Classifier {
	if baseURL == "" {
		baseURL = "https://openrouter.ai/api/v1"
	}
	if model == "" {
		model = "anthropic/claude-3-haiku"
	}
	return &Classifier{
		apiKey:  apiKey,
		baseURL: baseURL,
		model:   model,
		client:  &http.Client{Timeout: 30 * time.Second},
	}
}

// Classify sends the message text to an LLM and returns the structured result.
// If no LLM API key is configured, it defaults to "note" category.
func (c *Classifier) Classify(text string) (*ClassificationResult, error) {
	if c.apiKey == "" {
		// No LLM — default to note
		return &ClassificationResult{
			Category: "note",
			Title:    truncate(text, 80),
			Body:     text,
			Tags:     []string{},
		}, nil
	}

	// Build chat completion request (OpenAI-compatible API)
	reqBody := map[string]any{
		"model": c.model,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": text},
		},
		"temperature": 0.3,
		"max_tokens":  500,
	}

	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequest("POST", c.baseURL+"/chat/completions", bytes.NewReader(jsonBody))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.apiKey)

	// OpenRouter requires these headers
	if strings.Contains(c.baseURL, "openrouter") {
		req.Header.Set("HTTP-Referer", "https://wepsbot.railway.app")
		req.Header.Set("X-Title", "WEPSBot")
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("LLM request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("LLM returned %d: %s", resp.StatusCode, string(body))
	}

	var chatResp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&chatResp); err != nil {
		return nil, fmt.Errorf("decode LLM response: %w", err)
	}

	if len(chatResp.Choices) == 0 {
		return nil, fmt.Errorf("no choices in LLM response")
	}

	content := strings.TrimSpace(chatResp.Choices[0].Message.Content)

	// Extract JSON from response (handles markdown code fences)
	jsonStr := extractJSON(content)

	var result ClassificationResult
	if err := json.Unmarshal([]byte(jsonStr), &result); err != nil {
		return nil, fmt.Errorf("parse classification JSON: %w (raw: %s)", err, truncate(content, 200))
	}

	// Validate and sanitize category
	validCategories := map[string]bool{
		"todo": true, "job-role": true, "fund": true,
		"note": true, "read-later": true,
	}
	if !validCategories[result.Category] {
		log.Printf("Unknown category '%s' — defaulting to 'note'", result.Category)
		result.Category = "note"
	}

	// Sanitize fields
	if result.Tags == nil {
		result.Tags = []string{}
	}
	if result.Title == "" {
		result.Title = truncate(text, 80)
	}
	if result.Body == "" {
		result.Body = text
	}

	log.Printf("Classified: category=%s, title=%s, tags=%v", result.Category, truncate(result.Title, 50), result.Tags)
	return &result, nil
}

// extractJSON tries to find a JSON object in a string that may be wrapped
// in markdown code fences or surrounded by other text.
func extractJSON(s string) string {
	s = strings.TrimSpace(s)

	// Direct JSON
	if strings.HasPrefix(s, "{") {
		return s
	}

	// Strip markdown code fences: ```json ... ``` or ``` ... ```
	stripRe := regexp.MustCompile("(?s)```(?:json)?\\s*(\\{.*?\\})\\s*```")
	if m := stripRe.FindStringSubmatch(s); m != nil {
		return m[1]
	}

	// Fallback: find first { ... } block
	findRe := regexp.MustCompile(`\{[\s\S]*\}`)
	if m := findRe.FindString(s); m != "" {
		return m
	}

	return s // let json.Unmarshal fail with a clear error
}
