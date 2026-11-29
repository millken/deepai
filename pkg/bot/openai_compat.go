package bot

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/millken/deepai/pkg/models"
)

// OpenAI-compatible Chat Completions & Models endpoints so Open WebUI,
// Cherry Studio, Raycast, and Cursor can talk directly to deepai-bot with full
// tool, memory, and multi-bot persona support (docs/BOT_NEXT_DESIGN.md §6.2).

var (
	oaiHeartbeatInterval = heartbeatInterval
	maxOAISessions       = 1024
	// ErrTooManyOAISessions is returned when all maxOAISessions tracked OpenAI
	// sessions are actively busy and none can be evicted for a new request.
	ErrTooManyOAISessions = errors.New("bot: OpenAI session capacity reached; retry later or reuse X-DeepAI-Session")
)

type oaiSessionEntry struct {
	botID     string
	sessionID string
}

type oaiCreateWait struct {
	done chan struct{}
	sid  string
	err  error
}

type oaiChatRequest struct {
	Model    string       `json:"model"`
	Messages []oaiMessage `json:"messages"`
	Stream   bool         `json:"stream,omitempty"`
	User     string       `json:"user,omitempty"`
}

type oaiMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"` // string or []contentPart
}

// parseOpenAIModel resolves:
//   - "bot:<bot_id>" -> (bot_id, "")
//   - "bot:<bot_id>/<model_alias>" -> (bot_id, model_alias)
//   - "<model_alias>" -> ("default", model_alias)
func parseOpenAIModel(raw string) (botID, model string) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "bot:") {
		rest := strings.TrimPrefix(raw, "bot:")
		if slash := strings.Index(rest, "/"); slash >= 0 {
			return effectiveBotID(rest[:slash]), strings.TrimSpace(rest[slash+1:])
		}
		return effectiveBotID(rest), ""
	}
	return DefaultBotID, raw
}

func extractLatestOpenAIUserMessage(msgs []oaiMessage) (string, []models.MessageImage) {
	for i := len(msgs) - 1; i >= 0; i-- {
		if !strings.EqualFold(msgs[i].Role, "user") {
			continue
		}
		switch c := msgs[i].Content.(type) {
		case string:
			return strings.TrimSpace(c), nil
		case []any:
			var parts []string
			var images []models.MessageImage
			for _, rawPart := range c {
				pm, ok := rawPart.(map[string]any)
				if !ok {
					continue
				}
				switch pm["type"] {
				case "text":
					if t, _ := pm["text"].(string); strings.TrimSpace(t) != "" {
						parts = append(parts, t)
					}
				case "image_url":
					if iu, ok := pm["image_url"].(map[string]any); ok {
						if u, _ := iu["url"].(string); strings.HasPrefix(u, "data:") {
							if mt, b64, ok := parseDataURL(u); ok {
								images = append(images, models.MessageImage{MimeType: mt, Base64: b64})
							}
						}
					}
				}
			}
			return strings.TrimSpace(strings.Join(parts, "\n")), images
		}
	}
	return "", nil
}

func parseDataURL(u string) (mimeType, b64 string, ok bool) {
	rest := strings.TrimPrefix(u, "data:")
	comma := strings.Index(rest, ",")
	if comma <= 0 {
		return "", "", false
	}
	meta := rest[:comma]
	data := strings.TrimSpace(rest[comma+1:])
	if !strings.HasSuffix(strings.ToLower(meta), ";base64") || data == "" {
		return "", "", false
	}
	mt := strings.TrimSpace(meta[:len(meta)-len(";base64")])
	return mt, data, true
}

func (s *Server) handleOpenAIModels(w http.ResponseWriter, r *http.Request) {
	p := principalFromContext(r.Context())
	info := s.m.Info()
	now := time.Now().Unix()

	type oaiModel struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	var data []oaiModel
	if p.AllowsBot(DefaultBotID) {
		for _, m := range info.Models {
			data = append(data, oaiModel{ID: m.Name, Object: "model", Created: now, OwnedBy: "deepai-bot"})
		}
	}
	for _, b := range info.Bots {
		if !b.Enabled || !p.AllowsBot(b.ID) {
			continue
		}
		data = append(data, oaiModel{ID: "bot:" + b.ID, Object: "model", Created: now, OwnedBy: "deepai-bot"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (s *Server) handleOpenAIChatCompletions(w http.ResponseWriter, r *http.Request) {
	p := principalFromContext(r.Context())
	if !p.CanWrite() {
		writeError(w, http.StatusForbidden, "forbidden", "token role does not allow chat completions")
		return
	}
	var req oaiChatRequest
	if !readJSON(w, r, &req, false) {
		return
	}
	botID, modelAlias := parseOpenAIModel(req.Model)
	if !p.AllowsBot(botID) {
		writeError(w, http.StatusForbidden, "forbidden", "token is not authorized for bot "+botID)
		return
	}
	content, images := extractLatestOpenAIUserMessage(req.Messages)
	if content == "" && len(images) == 0 {
		writeError(w, http.StatusBadRequest, "empty_message", "no user message found in messages")
		return
	}

	sessionID := strings.TrimSpace(r.Header.Get("X-DeepAI-Session"))
	if sessionID != "" {
		s.touchOpenAISessionByID(sessionID)
	} else {
		var err error
		if user := strings.TrimSpace(req.User); user != "" {
			sessionID, err = s.getOrCreateOpenAIUserSession(botID, user, modelAlias)
		} else {
			sessionID, err = s.createOpenAIAnonymousSession(botID, modelAlias)
		}
		if err != nil {
			if errors.Is(err, ErrTooManyOAISessions) {
				writeError(w, http.StatusTooManyRequests, "too_many_sessions", err.Error())
				return
			}
			s.writeErr(w, err)
			return
		}
	}

	var sub *Subscription
	if req.Stream {
		var err error
		sub, _, _, err = s.m.SubscribeForBot(botID, sessionID, -1)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		defer sub.Close()
	}

	res, err := s.m.SubmitForBot(botID, sessionID, SendRequest{
		Content: content,
		Model:   modelAlias,
		Images:  images,
	}, SendOptions{})
	if err != nil {
		s.writeErr(w, err)
		return
	}
	turn := res.Turn
	compID := "chatcmpl-" + turn.ID
	created := time.Now().Unix()
	modelLabel := req.Model
	if modelLabel == "" {
		modelLabel = "bot:" + botID
	}

	w.Header().Set("X-DeepAI-Session", sessionID)

	if !req.Stream {
		select {
		case <-turn.Done():
			sum := turn.Summary()
			if sum == nil {
				writeError(w, http.StatusInternalServerError, "internal", "missing turn summary")
				return
			}
			if sum.Status == TurnFailed || sum.Status == TurnTimedOut {
				writeError(w, http.StatusBadGateway, string(sum.Status), sum.Error)
				return
			}
			finishReason := "stop"
			if sum.Status == TurnCancelled {
				finishReason = "length"
			}
			usageMap := map[string]int{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
			if sum.Usage != nil {
				usageMap["prompt_tokens"] = sum.Usage.InputTokens
				usageMap["completion_tokens"] = sum.Usage.OutputTokens
				usageMap["total_tokens"] = sum.Usage.InputTokens + sum.Usage.OutputTokens
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"id":      compID,
				"object":  "chat.completion",
				"created": created,
				"model":   modelLabel,
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": sum.FinalOutput,
					},
					"finish_reason": finishReason,
				}},
				"usage": usageMap,
			})
		case <-r.Context().Done():
			_ = s.m.cancelTurnWithSource(sessionID, turn.ID, cancelSourceClient)
		}
		return
	}

	// Stream standard OpenAI chat.completion.chunk SSE frames.
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	writeChunk := func(delta map[string]any, finish any) {
		frame := map[string]any{
			"id":      compID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   modelLabel,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			}},
		}
		raw, _ := json.Marshal(frame)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		_ = rc.Flush()
	}

	hbIv := oaiHeartbeatInterval
	if hbIv <= 0 {
		hbIv = heartbeatInterval
	}
	hb := time.NewTicker(hbIv)
	defer hb.Stop()

	sentContent := false
	writeChunk(map[string]any{"role": "assistant", "content": ""}, nil)
	for {
		select {
		case <-r.Context().Done():
			_ = s.m.cancelTurnWithSource(sessionID, turn.ID, cancelSourceClient)
			return
		case <-hb.C:
			_, _ = fmt.Fprint(w, ": heartbeat\n\n")
			_ = rc.Flush()
		case e, ok := <-sub.C:
			if !ok {
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
				_ = rc.Flush()
				return
			}
			if e.TurnID != turn.ID {
				continue
			}
			switch e.Type {
			case EventTextDelta:
				if e.Text != "" {
					sentContent = true
					writeChunk(map[string]any{"content": e.Text}, nil)
				}
			case EventTurnEnd:
				if !sentContent && e.Turn != nil {
					if e.Turn.FinalOutput != "" {
						sentContent = true
						writeChunk(map[string]any{"content": e.Turn.FinalOutput}, nil)
					} else if (e.Turn.Status == TurnFailed || e.Turn.Status == TurnTimedOut) && e.Turn.Error != "" {
						sentContent = true
						writeChunk(map[string]any{"content": "[Error: " + e.Turn.Error + "]"}, nil)
					}
				}
				finish := "stop"
				if e.Turn != nil && e.Turn.Status != TurnCompleted {
					finish = string(e.Turn.Status)
				}
				writeChunk(map[string]any{}, finish)
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
				_ = rc.Flush()
				return
			}
		}
	}
}

func removeStringOnce(slice []string, target string) []string {
	for i, v := range slice {
		if v == target {
			return append(slice[:i], slice[i+1:]...)
		}
	}
	return slice
}

func (s *Server) initOAIMapsLocked() {
	if s.oaiSessions == nil {
		s.oaiSessions = map[string]oaiSessionEntry{}
	}
	if s.oaiBySessionID == nil {
		s.oaiBySessionID = map[string]string{}
	}
	if s.oaiCreating == nil {
		s.oaiCreating = map[string]*oaiCreateWait{}
	}
}

func (s *Server) touchOpenAISessionByID(sessionID string) {
	if sessionID == "" {
		return
	}
	s.oaiMu.Lock()
	defer s.oaiMu.Unlock()
	if key, ok := s.oaiBySessionID[sessionID]; ok {
		if _, exists := s.oaiSessions[key]; exists {
			s.oaiSessionOrder = append(removeStringOnce(s.oaiSessionOrder, key), key)
		}
	}
}

// evictOpenAISessionsToLimit deletes the oldest idle tracked OpenAI sessions
// from both oaiSessions and Manager/Store until len(s.oaiSessions) <= limit.
// Sessions currently executing a turn (ErrBusy) are preserved and skipped.
func (s *Server) evictOpenAISessionsToLimit(limit int, keepKey string) error {
	if maxOAISessions <= 0 {
		return nil
	}
	if limit < 0 {
		limit = 0
	}
	busyKeys := map[string]struct{}{}
	for {
		s.oaiMu.Lock()
		if len(s.oaiSessions) <= limit {
			s.oaiMu.Unlock()
			return nil
		}
		var (
			candKey   string
			candEntry oaiSessionEntry
			found     bool
		)
		for _, k := range s.oaiSessionOrder {
			if k == keepKey {
				continue
			}
			if _, skipped := busyKeys[k]; skipped {
				continue
			}
			entry, ok := s.oaiSessions[k]
			if !ok {
				continue
			}
			candKey = k
			candEntry = entry
			found = true
			break
		}
		s.oaiMu.Unlock()
		if !found {
			return ErrTooManyOAISessions
		}

		err := s.m.DeleteSessionForBot(candEntry.botID, candEntry.sessionID)
		if err == nil || errors.Is(err, ErrNotFound) {
			s.oaiMu.Lock()
			if cur, ok := s.oaiSessions[candKey]; ok && cur == candEntry {
				delete(s.oaiSessions, candKey)
				if s.oaiBySessionID[candEntry.sessionID] == candKey {
					delete(s.oaiBySessionID, candEntry.sessionID)
				}
				s.oaiSessionOrder = removeStringOnce(s.oaiSessionOrder, candKey)
			}
			s.oaiMu.Unlock()
			continue
		}
		busyKeys[candKey] = struct{}{}
	}
}

func (s *Server) createTrackedOpenAISession(key, botID, title, modelAlias string) (string, error) {
	if maxOAISessions > 0 {
		if err := s.evictOpenAISessionsToLimit(maxOAISessions-1, ""); err != nil {
			return "", err
		}
	}
	info, err := s.m.CreateSessionForBot(botID, CreateSessionRequest{
		Title: title,
		Model: modelAlias,
	})
	if err != nil {
		return "", err
	}
	if key == "" {
		key = "anon\x00" + botID + "\x00" + info.ID
	}
	entry := oaiSessionEntry{botID: botID, sessionID: info.ID}

	s.oaiMu.Lock()
	s.initOAIMapsLocked()
	s.oaiSessions[key] = entry
	s.oaiBySessionID[info.ID] = key
	s.oaiSessionOrder = append(removeStringOnce(s.oaiSessionOrder, key), key)
	overCap := maxOAISessions > 0 && len(s.oaiSessions) > maxOAISessions
	s.oaiMu.Unlock()

	if overCap {
		if err := s.evictOpenAISessionsToLimit(maxOAISessions, key); err != nil {
			s.oaiMu.Lock()
			if cur, ok := s.oaiSessions[key]; ok && cur == entry {
				delete(s.oaiSessions, key)
				if s.oaiBySessionID[info.ID] == key {
					delete(s.oaiBySessionID, info.ID)
				}
				s.oaiSessionOrder = removeStringOnce(s.oaiSessionOrder, key)
			}
			s.oaiMu.Unlock()
			_ = s.m.DeleteSessionForBot(botID, info.ID)
			return "", err
		}
	}
	return info.ID, nil
}

func (s *Server) createOpenAIAnonymousSession(botID, modelAlias string) (string, error) {
	return s.createTrackedOpenAISession("", botID, "OpenAI: anonymous", modelAlias)
}

func (s *Server) getOrCreateOpenAIUserSession(botID, user, modelAlias string) (string, error) {
	key := "user\x00" + botID + "\x00" + user
	for {
		s.oaiMu.Lock()
		s.initOAIMapsLocked()
		entry, hasEntry := s.oaiSessions[key]
		inFlight := s.oaiCreating[key]
		if !hasEntry && inFlight == nil {
			wait := &oaiCreateWait{done: make(chan struct{})}
			s.oaiCreating[key] = wait
			s.oaiMu.Unlock()

			sid, err := s.createTrackedOpenAISession(key, botID, "OpenAI: "+user, modelAlias)
			wait.sid, wait.err = sid, err
			s.oaiMu.Lock()
			delete(s.oaiCreating, key)
			s.oaiMu.Unlock()
			close(wait.done)
			return sid, err
		}
		s.oaiMu.Unlock()

		if inFlight != nil {
			<-inFlight.done
			return inFlight.sid, inFlight.err
		}

		if _, _, err := s.m.GetSessionForBot(botID, entry.sessionID); err == nil {
			s.oaiMu.Lock()
			if cur, ok := s.oaiSessions[key]; ok && cur == entry {
				s.oaiSessionOrder = append(removeStringOnce(s.oaiSessionOrder, key), key)
			}
			s.oaiMu.Unlock()
			return entry.sessionID, nil
		}
		s.oaiMu.Lock()
		if cur, ok := s.oaiSessions[key]; ok && cur == entry {
			delete(s.oaiSessions, key)
			if s.oaiBySessionID[entry.sessionID] == key {
				delete(s.oaiBySessionID, entry.sessionID)
			}
			s.oaiSessionOrder = removeStringOnce(s.oaiSessionOrder, key)
		}
		s.oaiMu.Unlock()
	}
}
