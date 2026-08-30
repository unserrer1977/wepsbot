package main

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// ─── Message Handler ──────────────────────────────────────────────────────────

type MessageHandler struct {
	client         *whatsmeow.Client
	storage        *Storage
	classifier     *Classifier
	allowedSenders map[string]bool
}

func NewMessageHandler(client *whatsmeow.Client, storage *Storage, classifier *Classifier, allowed []string) *MessageHandler {
	m := make(map[string]bool)
	for _, s := range allowed {
		m[s] = true
	}
	return &MessageHandler{
		client:         client,
		storage:        storage,
		classifier:     classifier,
		allowedSenders: m,
	}
}

// Handle processes an incoming WhatsApp message: classifies it, stores it,
// and replies with a confirmation. Query commands are handled separately.
func (h *MessageHandler) Handle(evt *events.Message) error {
	// Only handle direct messages (not group messages)
	if evt.Info.Chat.Server == types.GroupServer {
		return nil
	}

	sender := evt.Info.Sender
	if sender.IsEmpty() {
		return nil
	}

	// Ignore messages from self (the bot's own number)
	if h.client.Store.ID != nil && sender.String() == h.client.Store.ID.String() {
		return nil
	}

	senderPhone := sender.User

	// Check sender whitelist
	if len(h.allowedSenders) > 0 && !h.allowedSenders[senderPhone] {
		log.Printf("Ignoring message from unauthorized sender: %s", senderPhone)
		return nil
	}

	// Extract text content
	text := evt.Message.GetConversation()
	if text == "" {
		if ext := evt.Message.GetExtendedTextMessage(); ext != nil {
			text = ext.GetText()
		}
	}
	if text == "" {
		return nil // Not a text message (image, audio, sticker, etc.)
	}

	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}

	log.Printf("Processing message from %s: %s", senderPhone, truncateForLog(text, 100))

	// Help command works without storage
	if helpRe.MatchString(text) {
		return h.reply(evt.Info.Chat, helpText())
	}

	// Storage check for everything else
	if h.storage == nil {
		return h.reply(evt.Info.Chat, "❌ Database not configured. Set DATABASE_URL to enable message storage.")
	}

	// Check if it's a query command (show/list/search/done/delete)
	if response, isQuery := h.handleQuery(text); isQuery {
		return h.reply(evt.Info.Chat, response)
	}

	// Classify via LLM and store
	result, err := h.classifier.Classify(text)
	if err != nil {
		log.Printf("Classification error: %v — saving as note", err)
		result = &ClassificationResult{
			Category: "note",
			Title:    truncate(text, 80),
			Body:     text,
			Tags:     []string{},
		}
	}

	item := Item{
		Category:      result.Category,
		Title:         result.Title,
		Body:          result.Body,
		Tags:          result.Tags,
		DueDate:       result.DueDate,
		RawMessage:    text,
		SenderPhone:   senderPhone,
		WhatsAppMsgID: evt.Info.ID,
	}

	id, err := h.storage.SaveItem(item)
	if err != nil {
		log.Printf("Failed to save item: %v", err)
		return h.reply(evt.Info.Chat, "❌ Sorry, I couldn't save that. Please try again.")
	}

	response := formatConfirmation(id, result)
	return h.reply(evt.Info.Chat, response)
}

func (h *MessageHandler) reply(chat types.JID, text string) error {
	_, err := h.client.SendMessage(context.Background(), chat, &waE2E.Message{
		Conversation: &text,
	})
	if err != nil {
		log.Printf("Failed to send reply: %v", err)
	}
	return err
}

// ─── Query Pattern Matching ──────────────────────────────────────────────────

var (
	todoQueryRe      = regexp.MustCompile(`(?i)^(show|list|my)\s+(todos?|tasks?)`)
	jobQueryRe       = regexp.MustCompile(`(?i)^(show|list|my)\s+(jobs?|roles?)`)
	fundQueryRe      = regexp.MustCompile(`(?i)^(show|list|my)\s+(funds?)`)
	noteQueryRe      = regexp.MustCompile(`(?i)^(show|list|my)\s+(notes?)`)
	readLaterQueryRe = regexp.MustCompile(`(?i)^(show|list|my)\s+(read.?later|reading\s+list)`)
	allQueryRe       = regexp.MustCompile(`(?i)^(show|list)\s+(all|everything|recent)`)
	helpRe           = regexp.MustCompile(`(?i)^(help|commands|\?|/help)`)
	searchRe         = regexp.MustCompile(`(?i)^search\s+(.+)`)
	completeRe       = regexp.MustCompile(`(?i)^(complete|done|finish)\s+#?(\d+)`)
	deleteRe         = regexp.MustCompile(`(?i)^(delete|remove|archive)\s+#?(\d+)`)
)

func (h *MessageHandler) handleQuery(text string) (string, bool) {
	// Complete an item
	if m := completeRe.FindStringSubmatch(text); m != nil {
		id, err := strconv.Atoi(m[2])
		if err != nil {
			return "❌ Invalid item number.", true
		}
		if err := h.storage.CompleteItem(id); err != nil {
			return fmt.Sprintf("❌ Couldn't complete item #%d.", id), true
		}
		return fmt.Sprintf("✅ Item #%d marked complete.", id), true
	}

	// Delete an item
	if m := deleteRe.FindStringSubmatch(text); m != nil {
		id, err := strconv.Atoi(m[2])
		if err != nil {
			return "❌ Invalid item number.", true
		}
		if err := h.storage.DeleteItem(id); err != nil {
			return fmt.Sprintf("❌ Couldn't delete item #%d.", id), true
		}
		return fmt.Sprintf("🗑️ Item #%d deleted.", id), true
	}

	// Search across all items
	if m := searchRe.FindStringSubmatch(text); m != nil {
		query := strings.TrimSpace(m[1])
		items, err := h.storage.SearchItems(query)
		if err != nil {
			return "❌ Search failed.", true
		}
		return formatListResponse("all", items), true
	}

	// Category-specific listings
	var category string
	switch {
	case todoQueryRe.MatchString(text):
		category = "todo"
	case jobQueryRe.MatchString(text):
		category = "job-role"
	case fundQueryRe.MatchString(text):
		category = "fund"
	case noteQueryRe.MatchString(text):
		category = "note"
	case readLaterQueryRe.MatchString(text):
		category = "read-later"
	case allQueryRe.MatchString(text):
		category = ""
	default:
		return "", false
	}

	items, err := h.storage.ListItems(category, 20)
	if err != nil {
		return "❌ Couldn't fetch items.", true
	}
	return formatListResponse(category, items), true
}

// ─── Formatting ───────────────────────────────────────────────────────────────

func formatConfirmation(id int, result *ClassificationResult) string {
	emoji := categoryEmoji(result.Category)
	name := categoryName(result.Category)

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("✅ Saved as %s %s (#%d)\n", emoji, name, id))
	sb.WriteString(fmt.Sprintf("Title: %s\n", result.Title))

	if len(result.Tags) > 0 {
		sb.WriteString("Tags: ")
		for i, tag := range result.Tags {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString("#" + tag)
		}
		sb.WriteString("\n")
	}

	if result.DueDate != nil {
		sb.WriteString(fmt.Sprintf("Due: %s\n", result.DueDate.Format("2006-01-02")))
	}

	return sb.String()
}

func formatListResponse(category string, items []Item) string {
	if len(items) == 0 {
		if category == "" || category == "all" {
			return "📭 No items found."
		}
		return fmt.Sprintf("📭 No %s found.", categoryName(category))
	}

	emoji := categoryEmoji(category)
	name := "Items"
	if category != "" {
		name = categoryName(category)
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("%s Your %s (%d):\n", emoji, name, len(items)))
	for _, item := range items {
		sb.WriteString(fmt.Sprintf("%d. %s", item.ID, item.Title))
		if item.DueDate != nil {
			sb.WriteString(fmt.Sprintf(" [due: %s]", item.DueDate.Format("Jan 2")))
		}
		if item.Completed {
			sb.WriteString(" ✓")
		}
		sb.WriteString("\n")
	}
	sb.WriteString("\nSend \"done #N\" to complete, \"delete #N\" to remove.")

	return sb.String()
}

func helpText() string {
	return `🤖 WEPSBot Commands

Just send me a message and I'll categorize it automatically:
  ✅ To-dos — tasks, reminders, action items
  💼 Job roles — postings, descriptions
  💰 Funds — investment fund info
  📝 Notes — general info to keep
  📚 Read later — articles, links, docs

Query commands:
  "show todos" — list your to-dos
  "show funds" — list fund entries
  "show notes" — list notes
  "show jobs" — list job roles
  "show read later" — reading list
  "show all" — everything recent
  "search keyword" — search all items

Manage items:
  "done 5" — mark item #5 complete
  "delete 5" — delete item #5

Just start typing to save something!`
}

func categoryEmoji(category string) string {
	switch category {
	case "todo":
		return "✅"
	case "job-role":
		return "💼"
	case "fund":
		return "💰"
	case "note":
		return "📝"
	case "read-later":
		return "📚"
	default:
		return "📋"
	}
}

func categoryName(category string) string {
	switch category {
	case "todo":
		return "To-dos"
	case "job-role":
		return "Job Roles"
	case "fund":
		return "Funds"
	case "note":
		return "Notes"
	case "read-later":
		return "Read Later"
	default:
		return "Items"
	}
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

func truncateForLog(s string, maxLen int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	return truncate(s, maxLen)
}
