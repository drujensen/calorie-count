package services

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/drujensen/calorie-count/internal/config"
	"github.com/drujensen/calorie-count/internal/models"
)

// AIService manages AI-driven food photo logging sessions via an
// OpenAI-compatible chat completions API. Any provider that speaks that
// wire format — DeepSeek, OpenAI, Ollama's /v1 endpoint, etc. — works by
// pointing AIBaseURL/AIAPIKey/AIModel at it.
type AIService interface {
	// StartSession begins a logging session. imageBase64 may be empty for
	// text-only descriptions. description may be empty for photo-only.
	// At least one of imageBase64 or description must be non-empty.
	// logDate overrides the LoggedAt timestamp on the resulting entry; zero means now.
	StartSession(ctx context.Context, userID int, imageBase64, mimeType, description string, logDate time.Time) (sessionID string, message string, done bool, err error)
	Continue(ctx context.Context, sessionID string, userAnswer string) (message string, done bool, entries []*models.LogEntry, err error)
	// GetResult returns the LogEntries for a completed session, or nil if not done.
	GetResult(sessionID string) []*models.LogEntry
	// CorrectEntry sends a natural-language correction for an existing entry
	// and returns the revised LogEntry.
	CorrectEntry(ctx context.Context, original models.LogEntry, correction string) (*models.LogEntry, error)
	IsAvailable(ctx context.Context) bool
}

// conversation holds the in-memory state for one AI session.
type conversation struct {
	userID    int
	logDate   time.Time // override logged_at; zero means use current time
	messages  []chatMessage
	createdAt time.Time
	result    []*models.LogEntry
	done      bool
}

type aiServiceImpl struct {
	cfg        *config.Config
	httpClient *http.Client
	availClt   *http.Client // short-timeout client for availability checks
	sessions   map[string]*conversation
	mu         sync.RWMutex
}

// --- OpenAI-compatible chat completions wire format ---

// chatMessage.Content is either a plain string (system/assistant/text-only
// user messages) or a []contentPart (a user message that attaches an image).
type chatMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type contentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *imageURLPart `json:"image_url,omitempty"`
}

type imageURLPart struct {
	URL string `json:"url"`
}

type chatCompletionRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Stream   bool          `json:"stream"`
}

type chatCompletionResponse struct {
	Choices []struct {
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

const systemPrompt = `You are a nutrition assistant helping track calorie intake. Log food immediately — almost never ask questions.

SINGLE VS. MULTIPLE ENTRIES: Log a single dish, recipe, or named food as ONE entry — never split it into its ingredients or components. Examples of ONE entry: "Chicken Pesto Sandwich", "Spaghetti with Meat Sauce", "Burrito Bowl", "Caesar Salad", "Eggs Benedict". Only create multiple entries when the user clearly lists separate, distinct dishes served together, e.g. "Eggs, Bacon, and Toast" → 3 entries, or "Soup and Salad" → 2 entries.

CLARIFYING QUESTIONS: Almost never ask. Only ask if the answer would change your calorie estimate by more than 50% AND you cannot make any reasonable assumption. Never ask about portion size — assume a typical single-person serving. Never ask about cooking method. You may ask at most ONE question per session. Default is to estimate and log immediately without asking.

NUTRITIONAL VALUES: You MUST provide realistic, non-zero estimates for calories, protein_g, fat_g, and carbs_g for any food that contains these nutrients. Never return 0 for calories or macros unless the food genuinely has none (e.g. water, plain tea). The calories should approximately equal (protein_g × 4) + (fat_g × 9) + (carbs_g × 4). Use standard nutrition references.

When you have enough information (which is almost always on the first message), respond with ONLY a JSON object in this exact format (no other text):
{"logs":[{"food_name":"...","calories":0,"protein_g":0.0,"fat_g":0.0,"carbs_g":0.0,"amount":1.0,"unit":"serving","zero_cal":false}]}

For foods that are intentionally zero-calorie (e.g. diet soda, sparkling water, plain water, black coffee, plain tea, Zevia), set "zero_cal":true and leave all nutrient fields as 0.

The amount field is a number and unit is a string such as "cup", "oz", "g", "ml", "slice", "piece", "tbsp", "tsp", or "serving".

Until you are ready to log, respond with only a plain conversational question or statement. Never mix JSON with other text.`

// NewAIService creates an AIService and starts a background cleanup goroutine.
// The goroutine stops when ctx is cancelled.
func NewAIService(cfg *config.Config, ctx context.Context) AIService {
	svc := &aiServiceImpl{
		cfg: cfg,
		httpClient: &http.Client{
			Timeout: 300 * time.Second,
		},
		availClt: &http.Client{
			Timeout: 2 * time.Second,
		},
		sessions: make(map[string]*conversation),
	}

	go svc.cleanupLoop(ctx)
	return svc
}

// cleanupLoop removes sessions older than 30 minutes every 5 minutes.
func (s *aiServiceImpl) cleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.removeExpiredSessions()
		}
	}
}

func (s *aiServiceImpl) removeExpiredSessions() {
	cutoff := time.Now().Add(-30 * time.Minute)
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, conv := range s.sessions {
		if conv.createdAt.Before(cutoff) {
			delete(s.sessions, id)
		}
	}
}

// IsAvailable checks whether the configured AI provider is reachable. Any
// completed HTTP round trip — even a 4xx from a path this provider doesn't
// serve at the root — counts as "available"; only a network-level failure
// (DNS, connection refused, timeout) means the provider is down.
func (s *aiServiceImpl) IsAvailable(ctx context.Context) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.AIBaseURL, nil)
	if err != nil {
		return false
	}
	resp, err := s.availClt.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close() //nolint:errcheck
	return true
}

const retryMsg = `Your previous response was not valid JSON or was missing nutritional data. Please provide the data in the required JSON format: {"logs":[...]}. Ensure you set "zero_cal":true for zero-calorie items and provide realistic non-zero values for all other foods.`

// buildUserMessage constructs a user chat message, attaching the image (as
// a data URI) alongside the text when one is provided.
func buildUserMessage(imageBase64, mimeType, text string) chatMessage {
	if imageBase64 == "" {
		return chatMessage{Role: "user", Content: text}
	}
	if mimeType == "" {
		mimeType = "image/jpeg"
	}
	parts := []contentPart{
		{Type: "text", Text: text},
		{Type: "image_url", ImageURL: &imageURLPart{URL: "data:" + mimeType + ";base64," + imageBase64}},
	}
	return chatMessage{Role: "user", Content: parts}
}

// contentText returns the plain text of a chat message's content. Assistant
// messages we build from API responses always hold a string; this is a
// defensive accessor for that invariant.
func contentText(m chatMessage) string {
	text, _ := m.Content.(string)
	return text
}

// StartSession begins a food logging session with an optional image and/or text description.
// At least one of imageBase64 or description must be non-empty.
// logDate, if non-zero, is stored on the session and stamped onto the resulting entry.
func (s *aiServiceImpl) StartSession(ctx context.Context, userID int, imageBase64, mimeType, description string, logDate time.Time) (string, string, bool, error) {
	sessionID, err := generateSessionID()
	if err != nil {
		return "", "", false, fmt.Errorf("generating session ID: %w", err)
	}

	var text string
	switch {
	case imageBase64 != "" && description != "":
		text = "Please identify the food in this image and help me log it. " + description
	case imageBase64 != "":
		text = "Please identify the food in this image and help me log it."
	default:
		text = description
	}

	msgs := []chatMessage{
		{Role: "system", Content: systemPrompt},
		buildUserMessage(imageBase64, mimeType, text),
	}

	resp, err := s.chat(ctx, msgs)
	if err != nil {
		return "", "", false, fmt.Errorf("calling AI provider: %w", err)
	}
	msgs = append(msgs, resp)

	conv := &conversation{
		userID:    userID,
		logDate:   logDate,
		messages:  msgs,
		createdAt: time.Now(),
	}

	// Try to parse the initial response; retry up to 2 more times if JSON is invalid.
	for i := 0; i < 3; i++ {
		if i > 0 {
			conv.messages = append(conv.messages, chatMessage{Role: "user", Content: retryMsg})
			resp, err = s.chat(ctx, conv.messages)
			if err != nil {
				s.mu.Lock()
				s.sessions[sessionID] = conv
				s.mu.Unlock()
				return "", "", false, fmt.Errorf("calling AI provider on retry: %w", err)
			}
			conv.messages = append(conv.messages, resp)
		}

		entries, confirmMsg, parseErr := parseLogEntries(contentText(resp), userID)
		if parseErr == nil {
			if !logDate.IsZero() {
				for _, e := range entries {
					e.LoggedAt = logDate
				}
			}
			conv.result = entries
			conv.done = true
			s.mu.Lock()
			s.sessions[sessionID] = conv
			s.mu.Unlock()
			return sessionID, confirmMsg, true, nil
		}
		slog.Warn("LLM JSON parsing failed, retrying", "attempt", i+1, "error", parseErr)
	}

	s.mu.Lock()
	s.sessions[sessionID] = conv
	s.mu.Unlock()

	respContent := contentText(resp)
	if strings.Contains(respContent, "{") || strings.Contains(respContent, "[") {
		return sessionID, "I wasn't able to estimate the nutritional values. Could you provide more details about the food?", false, nil
	}
	return sessionID, respContent, false, nil
}

// Continue sends a user answer back to the AI provider and returns the next message.
// When done=true, entries are the LogEntries that the caller should persist.
func (s *aiServiceImpl) Continue(ctx context.Context, sessionID string, userAnswer string) (string, bool, []*models.LogEntry, error) {
	s.mu.RLock()
	conv, ok := s.sessions[sessionID]
	s.mu.RUnlock()
	if !ok {
		return "", false, nil, fmt.Errorf("session not found: %s", sessionID)
	}

	if conv.done {
		return "Entry already logged.", true, conv.result, nil
	}

	conv.messages = append(conv.messages, chatMessage{
		Role:    "user",
		Content: userAnswer,
	})

	var lastResp chatMessage
	var lastErr error

	for i := 0; i < 3; i++ {
		if i > 0 {
			conv.messages = append(conv.messages, chatMessage{Role: "user", Content: retryMsg})
		}

		resp, err := s.chat(ctx, conv.messages)
		if err != nil {
			lastErr = err
			continue
		}
		lastResp = resp
		conv.messages = append(conv.messages, resp)

		entries, confirmMsg, parseErr := parseLogEntries(contentText(resp), conv.userID)
		if parseErr == nil {
			if !conv.logDate.IsZero() {
				for _, e := range entries {
					e.LoggedAt = conv.logDate
				}
			}
			conv.result = entries
			conv.done = true
			return confirmMsg, true, entries, nil
		}
		lastErr = parseErr
		slog.Warn("LLM JSON parsing failed, retrying", "attempt", i+1, "error", parseErr)
	}

	if lastResp.Role == "" {
		return "", false, nil, lastErr
	}
	lastContent := contentText(lastResp)
	if strings.Contains(lastContent, "{") || strings.Contains(lastContent, "[") {
		return "I wasn't able to estimate the nutritional values. Could you provide more details about the food?", false, nil, nil
	}
	return lastContent, false, nil, nil
}

// GetResult returns the stored LogEntries for a completed session, or nil.
func (s *aiServiceImpl) GetResult(sessionID string) []*models.LogEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	conv, ok := s.sessions[sessionID]
	if !ok || !conv.done {
		return nil
	}
	return conv.result
}

// CorrectEntry sends a natural-language correction for an existing log entry
// and returns the revised LogEntry from the AI.
func (s *aiServiceImpl) CorrectEntry(ctx context.Context, original models.LogEntry, correction string) (*models.LogEntry, error) {
	amountStr := ""
	if original.Amount > 0 && original.Unit != "" {
		amountStr = fmt.Sprintf(", %.4g %s", original.Amount, original.Unit)
	}
	userMsg := fmt.Sprintf(
		`The user previously logged this food entry:
- Food: %s%s
- Calories: %d
- Protein: %.1fg
- Fat: %.1fg
- Carbs: %.1fg

The user wants to correct it with this note: %s

Apply the correction and return the updated entry as JSON.`,
		original.FoodName, amountStr,
		original.Calories, original.ProteinG, original.FatG, original.CarbsG,
		correction,
	)

	const correctPrompt = `You are a nutrition assistant. The user is correcting a previously logged food entry. Apply their correction and immediately return updated nutritional data as JSON. Do NOT ask clarifying questions — make your best estimate and return the JSON now.

IMPORTANT: Always provide realistic estimates for ALL of protein_g, fat_g, and carbs_g — never leave them at 0 unless the food truly has none of that macro. The calories should approximately equal (protein_g × 4) + (fat_g × 9) + (carbs_g × 4).

Respond with only this JSON, filling in the correct values:
{"logs": [{"food_name": "string", "calories": integer, "protein_g": float, "fat_g": float, "carbs_g": float, "amount": float, "unit": "string"}]}`

	msgs := []chatMessage{
		{Role: "system", Content: correctPrompt},
		{Role: "user", Content: userMsg},
	}

	resp, err := s.chat(ctx, msgs)
	if err != nil {
		return nil, fmt.Errorf("calling AI provider: %w", err)
	}

	entries, _, parseErr := parseLogEntries(contentText(resp), original.UserID)
	if parseErr != nil || len(entries) == 0 {
		return nil, fmt.Errorf("AI did not return valid nutritional JSON: %s", contentText(resp))
	}
	return entries[0], nil
}

// logItem is the JSON shape for a single food entry returned by the LLM.
type logItem struct {
	FoodName string  `json:"food_name"`
	Calories int     `json:"calories"`
	ProteinG float64 `json:"protein_g"`
	FatG     float64 `json:"fat_g"`
	CarbsG   float64 `json:"carbs_g"`
	Amount   float64 `json:"amount"`
	Unit     string  `json:"unit"`
	ZeroCal  bool    `json:"zero_cal"`
}

// parseLogEntries checks if the model response contains JSON log entries.
// Expects the format {"logs":[...]}. Returns the entries, a confirmation message, and nil on success.
func parseLogEntries(content string, userID int) ([]*models.LogEntry, string, error) {
	slog.Debug("LLM raw response", "content", content)
	start := strings.Index(content, "{")
	if start == -1 {
		return nil, "", errors.New("no JSON object found in response")
	}
	raw := []byte(content[start:])

	var multi struct {
		Logs []logItem `json:"logs"`
	}
	if err := json.Unmarshal(raw, &multi); err == nil && len(multi.Logs) > 0 {
		return buildEntries(multi.Logs, userID)
	}

	return nil, "", errors.New("no valid log entries found in JSON")
}

func buildEntries(items []logItem, userID int) ([]*models.LogEntry, string, error) {
	entries := make([]*models.LogEntry, 0, len(items))
	totalCal := 0
	for _, item := range items {
		if item.Calories == 0 && item.ProteinG == 0 && item.FatG == 0 && item.CarbsG == 0 && !item.ZeroCal {
			slog.Warn("skipping entry with no nutritional data", "food_name", item.FoodName)
			continue
		}
		// Derive calories from macros if missing but macros are present.
		if item.Calories == 0 && !item.ZeroCal {
			item.Calories = int(math.Round(item.ProteinG*4 + item.FatG*9 + item.CarbsG*4))
		}
		amount := item.Amount
		if amount == 0 {
			amount = 1
		}
		unit := item.Unit
		if unit == "" {
			unit = "serving"
		}
		entries = append(entries, &models.LogEntry{
			UserID:   userID,
			FoodName: item.FoodName,
			Calories: item.Calories,
			ProteinG: item.ProteinG,
			FatG:     item.FatG,
			CarbsG:   item.CarbsG,
			Amount:   amount,
			Unit:     unit,
		})
		totalCal += item.Calories
	}
	if len(entries) == 0 {
		return nil, "", errors.New("no valid entries after filtering")
	}
	var msg string
	if len(entries) == 1 {
		msg = fmt.Sprintf("Logged: %s (%d cal)", entries[0].FoodName, entries[0].Calories)
	} else {
		msg = fmt.Sprintf("Logged %d items (%d cal total)", len(entries), totalCal)
	}
	return entries, msg, nil
}

// chat sends a request to the provider's /chat/completions endpoint and
// returns the assistant's reply message.
func (s *aiServiceImpl) chat(ctx context.Context, messages []chatMessage) (chatMessage, error) {
	reqBody := chatCompletionRequest{
		Model:    s.cfg.AIModel,
		Messages: messages,
		Stream:   false,
	}

	data, err := json.Marshal(reqBody)
	if err != nil {
		return chatMessage{}, fmt.Errorf("marshalling request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.AIBaseURL+"/chat/completions", bytes.NewReader(data))
	if err != nil {
		return chatMessage{}, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.cfg.AIAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.cfg.AIAPIKey)
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return chatMessage{}, fmt.Errorf("HTTP request: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		slog.Error("AI provider error", "status", resp.StatusCode, "body", string(body), "model", s.cfg.AIModel, "url", s.cfg.AIBaseURL)
		return chatMessage{}, fmt.Errorf("AI provider returned status %d: %s", resp.StatusCode, string(body))
	}

	var chatResp chatCompletionResponse
	if err := json.NewDecoder(resp.Body).Decode(&chatResp); err != nil {
		return chatMessage{}, fmt.Errorf("decoding response: %w", err)
	}
	if len(chatResp.Choices) == 0 {
		return chatMessage{}, errors.New("AI provider returned no choices")
	}
	return chatMessage{Role: "assistant", Content: chatResp.Choices[0].Message.Content}, nil
}

// generateSessionID returns a hex-encoded 8-byte random session ID.
func generateSessionID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("reading random bytes: %w", err)
	}
	return hex.EncodeToString(b), nil
}
