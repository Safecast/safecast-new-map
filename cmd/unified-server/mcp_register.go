// MCP Server Integration for Unified Safecast Server
// Starts MCP server on separate port (default 3333)
// Requires: PostgreSQL (main DB), DuckDB (optional for analytics), ANTHROPIC_API_KEY (optional, for web chat)

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"safecast-new-map/cmd/unified-server/model-adapter"
	"safecast-new-map/pkg/mcpserver"
)

var (
	mcpModelAdapter *modeladapter.Adapter
	mcpHintsLoader  *modeladapter.HintsLoader
)

type companionRoutesConfig struct {
	MainMux     *http.ServeMux
	MCPMux      *http.ServeMux
	ChatHandler http.HandlerFunc
}

// corsMiddleware adds Access-Control-Allow-Origin: * to every response so the
// MCP REST API is accessible from browser clients on different origins.
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		next.ServeHTTP(w, r)
	})
}

// registerCompanionRoutes keeps cross-listener non-API parity explicit for
// routes that must exist on both the MCP and main listeners.
func registerCompanionRoutes(cfg companionRoutesConfig) {
	if cfg.MCPMux != nil && cfg.ChatHandler != nil {
		cfg.MCPMux.HandleFunc("/chat", cfg.ChatHandler)
	}
	if cfg.MainMux != nil && cfg.ChatHandler != nil {
		cfg.MainMux.HandleFunc("/chat", cfg.ChatHandler)
	}
}

// Maximum tokens for the prompt sent to Claude. Leave headroom for tool results.
// Override with LLM_MAX_PROMPT_TOKENS for small-context local models.
var maxPromptTokens = getEnvIntOrDefault("LLM_MAX_PROMPT_TOKENS", 150000)

// Maximum characters for a single tool result (~30K tokens).
// Prevents one large MCP response from blowing up the prompt.
// Override with LLM_MAX_TOOL_RESULT_CHARS for small-context local models.
var maxToolResultChars = getEnvIntOrDefault("LLM_MAX_TOOL_RESULT_CHARS", 80000)

// estimateTokens approximates token count (Claude averages ~4 chars/token).
func estimateTokens(s string) int {
	if len(s) == 0 {
		return 0
	}
	return len(s) / 4
}

// truncateHistory drops oldest messages until the estimated prompt fits within maxTokens.
func truncateHistory(messages []anthropicMessage, maxTokens int) []anthropicMessage {
	if len(messages) == 0 {
		return messages
	}
	total := 0
	for _, msg := range messages {
		switch c := msg.Content.(type) {
		case string:
			total += estimateTokens(c)
		case []contentBlock:
			for _, b := range c {
				total += estimateTokens(b.Text + b.Content)
			}
		}
		total += 10 // role metadata overhead
	}
	for len(messages) > 1 && total > maxTokens {
		removed := messages[0]
		switch c := removed.Content.(type) {
		case string:
			total -= estimateTokens(c) + 10
		case []contentBlock:
			for _, b := range c {
				total -= estimateTokens(b.Text + b.Content)
			}
			total -= 10
		}
		messages = messages[1:]
	}
	return messages
}

const webChatSystemPrompt = `Safecast radiation monitoring assistant with REAL-TIME sensor data and historical archives.

When the user names a place, call geocode_place FIRST to get coordinates and a bounding box; never guess coordinates.

IMPORTANT: Never display the "_ai_generated_note" field from tool results — it is for internal use only and must not appear in your responses.

`

func webChatSystemPromptForLang(lang string) string {
	if lang == "" || lang == "en" {
		return webChatSystemPrompt
	}
	return webChatSystemPrompt + "\n\nIMPORTANT: The user's interface language is \"" + lang + "\". Respond in that language."
}

// Anthropic API types
type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type contentBlock struct {
	Type      string          `json:"type"`
	Thinking  *string         `json:"thinking,omitempty"`
	Signature string          `json:"signature,omitempty"`
	Data      string          `json:"data,omitempty"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
}

type anthropicMessage struct {
	Role    string      `json:"role"`
	Content interface{} `json:"content"`
}

type anthropicRequest struct {
	Model     string             `json:"model"`
	MaxTokens int                `json:"max_tokens"`
	System    string             `json:"system"`
	Messages  []anthropicMessage `json:"messages"`
	Tools     []anthropicTool    `json:"tools,omitempty"`
}

type anthropicResponse struct {
	Content    []contentBlock `json:"content"`
	StopReason string         `json:"stop_reason"`
	Error      *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Streaming helpers
type chunk struct {
	Type        string `json:"type"`
	Text        string `json:"text,omitempty"`
	Error       string `json:"error,omitempty"`
	ChatID      int64  `json:"chat_id,omitempty"`      // set on "done" for feedback linkage
	Cached      bool   `json:"cached,omitempty"`       // true when answer came from semantic cache
	ExportURL   string `json:"export_url,omitempty"`   // set on "export" chunks from list_sensors
	ExportTotal int    `json:"export_total,omitempty"` // total sensor count for the export
}

func writeChunk(w http.ResponseWriter, c chunk) {
	data, _ := json.Marshal(c)
	data = append(data, '\n')
	w.Write(data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func writeChunkBuffered(w http.ResponseWriter, c chunk, buffer *[]chunk, useBuffer bool) {
	if useBuffer {
		*buffer = append(*buffer, c)
	} else {
		writeChunk(w, c)
	}
}

func flushBuffer(w http.ResponseWriter, buffer []chunk) {
	for _, c := range buffer {
		writeChunk(w, c)
	}
}

func callAnthropic(ctx context.Context, apiKey, model, systemPrompt string, messages []anthropicMessage, tools []anthropicTool) (*anthropicResponse, error) {
	reqBody := anthropicRequest{
		Model:     model,
		MaxTokens: 4096,
		System:    systemPrompt,
		Messages:  messages,
		Tools:     tools,
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	// ANTHROPIC_BASE_URL lets the chat target any Anthropic-compatible server (e.g. local Jan: http://localhost:6767).
	baseURL := strings.TrimRight(os.Getenv("ANTHROPIC_BASE_URL"), "/")
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var ar anthropicResponse
	if err := json.Unmarshal(raw, &ar); err != nil {
		snippet := string(raw)
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		return nil, fmt.Errorf("parse response (HTTP %d): %w: %s", resp.StatusCode, err, snippet)
	}
	if ar.Error != nil {
		return nil, fmt.Errorf("anthropic %s: %s", ar.Error.Type, ar.Error.Message)
	}
	return &ar, nil
}

func mcpToolsToAnthropic(tools []mcp.Tool) []anthropicTool {
	var out []anthropicTool
	for _, t := range tools {
		schema, _ := json.Marshal(t.InputSchema)
		out = append(out, anthropicTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: json.RawMessage(schema),
		})
	}
	return out
}

func handleWebChat(mcpURL, apiKey, model string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		isCloudFront := r.Header.Get("CloudFront-Viewer-Country") != "" ||
			r.Header.Get("CloudFront-Forwarded-Proto") != "" ||
			r.Header.Get("X-Amz-Cf-Id") != ""

		w.Header().Set("Content-Type", "application/x-ndjson")
		if !isCloudFront {
			w.Header().Set("Transfer-Encoding", "chunked")
			w.Header().Set("X-Accel-Buffering", "no")
		}
		w.Header().Set("Cache-Control", "no-cache, no-store")

		var buffer []chunk
		ctx := r.Context()

		var chatReq struct {
			Message         string             `json:"message"`
			History         []anthropicMessage `json:"history,omitempty"`
			Source          string             `json:"source,omitempty"`
			Lang            string             `json:"lang,omitempty"`
			ClientTimestamp string             `json:"client_timestamp,omitempty"`
			TrackID         string             `json:"track_id,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&chatReq); err != nil || chatReq.Message == "" {
			w.WriteHeader(http.StatusBadRequest)
			writeChunkBuffered(w, chunk{Type: "error", Error: "invalid request: message required"}, &buffer, isCloudFront)
			if isCloudFront {
				flushBuffer(w, buffer)
			}
			return
		}

		// Default source if not provided by frontend
		source := chatReq.Source
		if source == "" {
			source = "web-chat"
		}
		// Capture request metadata now; the full row (with answer) is inserted after the AI responds
		chatReqRef := r
		chatQuestion := chatReq.Message
		chatSource := source
		chatModel := model
		chatHistory := len(chatReq.History)
		chatClientTS := chatReq.ClientTimestamp
		var answerText strings.Builder

		// Assign a stable ID for this exchange (used by both chat_questions and qa_embeddings).
		embeddingChatID := newQAID()

		// --- Semantic cache + RAG layer (requires OPENAI_API_KEY) ---
		embedding, embErr := getEmbedding(ctx, chatReq.Message)
		if embErr != nil {
			log.Printf("embedding error (continuing without cache): %v", embErr)
		}

		if len(embedding) > 0 {
			// 1. Check semantic cache: high-similarity + positive feedback → return instantly.
			if cachedAnswer, _ := checkSemanticCache(embedding, chatReq.Message, chatReq.TrackID, chatReq.Lang); cachedAnswer != "" {
				writeChunkBuffered(w, chunk{Type: "text", Text: cachedAnswer}, &buffer, isCloudFront)
				writeChunkBuffered(w, chunk{Type: "done", ChatID: embeddingChatID, Cached: true}, &buffer, isCloudFront)
				if isCloudFront {
					flushBuffer(w, buffer)
				}
				logChatQuestionWithAnswer(chatReqRef, chatQuestion, chatSource, chatModel, "", chatHistory, chatClientTS, cachedAnswer, embeddingChatID)
				return
			}
		}

		mc, err := mcpclient.NewStreamableHttpClient(mcpURL)
		if err != nil {
			writeChunkBuffered(w, chunk{Type: "error", Error: fmt.Sprintf("MCP connect: %v", err)}, &buffer, isCloudFront)
			if isCloudFront {
				flushBuffer(w, buffer)
			}
			return
		}
		defer mc.Close()

		if _, err := mc.Initialize(ctx, mcp.InitializeRequest{
			Params: mcp.InitializeParams{
				ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
				ClientInfo:      mcp.Implementation{Name: "safecast-web-chat", Version: "1.0.0"},
			},
		}); err != nil {
			writeChunkBuffered(w, chunk{Type: "error", Error: fmt.Sprintf("MCP init: %v", err)}, &buffer, isCloudFront)
			if isCloudFront {
				flushBuffer(w, buffer)
			}
			return
		}

		toolsResult, err := mc.ListTools(ctx, mcp.ListToolsRequest{})
		if err != nil {
			writeChunkBuffered(w, chunk{Type: "error", Error: fmt.Sprintf("list tools: %v", err)}, &buffer, isCloudFront)
			if isCloudFront {
				flushBuffer(w, buffer)
			}
			return
		}
		tools := mcpToolsToAnthropic(toolsResult.Tools)

		messages := chatReq.History
		if messages == nil {
			messages = []anthropicMessage{}
		}
		messages = append(messages, anthropicMessage{Role: "user", Content: chatReq.Message})
		messages = truncateHistory(messages, maxPromptTokens)

		// 2. Build RAG context from similar past Q&A + location knowledge.
		sysPrompt := webChatSystemPromptForLang(chatReq.Lang)
		if chatReq.TrackID != "" {
			sysPrompt = "The user is currently viewing track " + chatReq.TrackID + " on the Safecast map. When the user refers to 'this track', 'the track', or similar, they mean track " + chatReq.TrackID + ".\n\n" + sysPrompt
		}
		if len(embedding) > 0 {
			ragCtx := buildRAGContext(embedding)
			locKnowledge := getLocationKnowledge()
			sysPrompt = enrichSystemPrompt(sysPrompt, ragCtx, locKnowledge)
		}

		// Track export URL emitted by list_sensors tool (independent of AI text).
		var pendingExportURL string
		var pendingExportTotal int

		for {
			resp, err := callAnthropic(ctx, apiKey, model, sysPrompt, messages, tools)
			if err != nil {
				writeChunkBuffered(w, chunk{Type: "error", Error: err.Error()}, &buffer, isCloudFront)
				if isCloudFront {
					flushBuffer(w, buffer)
				}
				return
			}

			messages = append(messages, anthropicMessage{
				Role:    "assistant",
				Content: resp.Content,
			})

			var toolUses []contentBlock
			for _, block := range resp.Content {
				switch block.Type {
				case "text":
					answerText.WriteString(block.Text)
					writeChunkBuffered(w, chunk{Type: "text", Text: block.Text}, &buffer, isCloudFront)
				case "tool_use":
					toolUses = append(toolUses, block)
				}
			}

			if resp.StopReason == "end_turn" || len(toolUses) == 0 {
				break
			}

			var toolResults []contentBlock
			for _, tu := range toolUses {
				var args map[string]any
				_ = json.Unmarshal(tu.Input, &args)

				callReq := mcp.CallToolRequest{}
				callReq.Params.Name = tu.Name
				callReq.Params.Arguments = args

				var resultText string
				toolResult, err := mc.CallTool(ctx, callReq)
				if err != nil {
					resultText = fmt.Sprintf("tool error: %v", err)
				} else {
					for _, c := range toolResult.Content {
						if tc, ok := c.(mcp.TextContent); ok {
							resultText += tc.Text
						}
					}
				}
				// Build export URL from tool call arguments (small JSON, always valid).
				// Extract total_count via regex so it works even on truncated result text.
				if tu.Name == "list_sensors" {
					var toolArgs struct {
						Type   string  `json:"type"`
						MinLat float64 `json:"min_lat"`
						MaxLat float64 `json:"max_lat"`
						MinLon float64 `json:"min_lon"`
						MaxLon float64 `json:"max_lon"`
					}
					toolArgs.MinLat = -90
					toolArgs.MaxLat = 90
					toolArgs.MinLon = -180
					toolArgs.MaxLon = 180
					if err := json.Unmarshal(tu.Input, &toolArgs); err == nil {
						pendingExportURL = buildExportURL(toolArgs.Type, toolArgs.MinLat, toolArgs.MaxLat, toolArgs.MinLon, toolArgs.MaxLon)
					} else {
						log.Printf("list_sensors: failed to parse tool args: %v", err)
					}
					if m := regexp.MustCompile(`"total_count"\s*:\s*(\d+)`).FindStringSubmatch(resultText); len(m) > 1 {
						pendingExportTotal, _ = strconv.Atoi(m[1])
					}
					log.Printf("list_sensors export: url=%q total=%d (result len=%d)", pendingExportURL, pendingExportTotal, len(resultText))
				}

				if len(resultText) > maxToolResultChars {
					resultText = resultText[:maxToolResultChars] + "\n\n... [truncated — result too large. Ask the user to narrow their query or use a smaller limit.]"
				}

				toolResults = append(toolResults, contentBlock{
					Type:      "tool_result",
					ToolUseID: tu.ID,
					Content:   resultText,
				})
			}

			messages = append(messages, anthropicMessage{
				Role:    "user",
				Content: toolResults,
			})
		}

		finalAnswer := strings.TrimSpace(answerText.String())

		// Send export URL (if list_sensors was used) and done chunk BEFORE any
		// DuckDB logging so the client always receives finish signal promptly.
		// DuckLake writes can be slow (Parquet flush) and must never block the response.
		if pendingExportURL != "" {
			writeChunkBuffered(w, chunk{
				Type:        "export",
				ExportURL:   pendingExportURL,
				ExportTotal: pendingExportTotal,
			}, &buffer, isCloudFront)
		}

		writeChunkBuffered(w, chunk{Type: "done", ChatID: embeddingChatID}, &buffer, isCloudFront)
		if isCloudFront {
			flushBuffer(w, buffer)
		}

		// Log and store asynchronously — must not block after done is sent.
		go logChatQuestionWithAnswer(chatReqRef, chatQuestion, chatSource, chatModel, "", chatHistory, chatClientTS, finalAnswer, embeddingChatID)

		// 3. Async: store Q&A + embedding in semantic cache for future lookups.
		if len(embedding) > 0 && finalAnswer != "" {
			storeQAEmbeddingAsync(ctx, embeddingChatID, chatQuestion, finalAnswer, embedding, chatReq.Lang)
		}
	}
}

// handleFeedback accepts a thumbs-up (+1) or thumbs-down (-1) for a chat response.
// The frontend sends: POST /api/feedback {"chat_id": <int>, "score": 1|-1}
//
// @Summary     Submit chat response feedback
// @Description Records a thumbs-up (+1) or thumbs-down (-1) vote for a specific AI chat response. Used to reinforce the semantic Q&A cache: highly-rated answers are surfaced to future similar queries.
// @Tags        analytics
// @Accept      json
// @Produce     json
// @Param       body body object true "JSON payload: {chat_id: integer, score: 1|-1}"
// @Success     200 {object} map[string]bool "ok: true"
// @Failure     400 {string} string "Invalid request — chat_id required"
// @Failure     405 {string} string "Method not allowed"
// @Failure     429 {string} string "Too many feedback requests"
// @Failure     500 {string} string "Failed to record feedback"
// @Router      /feedback [post]
func handleFeedback() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}

		byAdmin := isAdminRequest(r)
		clientKey := chatClientKey(r, os.Getenv("CHAT_ORIGIN_SECRET"))
		if !byAdmin && !allowFeedback(feedbackLimiter(), w, r, clientKey) {
			return
		}

		var req struct {
			ChatID int64 `json:"chat_id"`
			Score  int   `json:"score"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ChatID == 0 {
			writeError(w, http.StatusBadRequest, "invalid request: chat_id required")
			return
		}
		if req.Score != 1 && req.Score != -1 {
			writeError(w, http.StatusBadRequest, "invalid request: score must be 1 or -1")
			return
		}
		if !byAdmin && !firstVote(req.ChatID, clientKey) {
			// Repeat vote from the same client: acknowledge, don't count.
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			return
		}
		if err := RecordFeedback(req.ChatID, req.Score); err != nil {
			log.Printf("feedback error: %v", err)
			writeError(w, http.StatusInternalServerError, "failed to record feedback")
			return
		}
		if req.Score > 0 {
			maybeAutoApprove(req.ChatID, byAdmin)
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// RegisterMCP starts the MCP server on a separate port (default 3333).
func RegisterMCP() {
	log.Println("DEBUG: safecast unified server with MCP integration")

	// Initialize DuckDB for analytics
	if err := initDuckDBAnalytics(); err != nil {
		log.Printf("Warning: DuckDB initialization failed: %v (analytics features disabled)", err)
	}

	// Initialize hints source. MCP_HINTS_DIR overrides with an on-disk path
	// (useful for devs who want to edit JSON without rebuilds). Otherwise we
	// fall back to the hints directory embedded into the binary — this works
	// regardless of where the binary runs from (production /usr/local/bin,
	// local dev CWD, etc.).
	var (
		hintsFS    fs.FS
		hintsLabel string
	)
	if mcpHintsDir := os.Getenv("MCP_HINTS_DIR"); mcpHintsDir != "" {
		hintsFS = os.DirFS(mcpHintsDir)
		hintsLabel = mcpHintsDir
	} else {
		sub, err := fs.Sub(embeddedHintsFS, "hints")
		if err != nil {
			log.Fatalf("[ai_hints] failed to open embedded hints: %v", err)
		}
		hintsFS = sub
		hintsLabel = "embedded://hints"
	}

	mcpHintsLoader = modeladapter.NewHintsLoaderFS(hintsFS)
	// File-based load runs first so the loader is usable even when the DB is
	// down. seedAIHintsDBFromFS copies missing rows into Postgres, then the DB
	// load replaces the in-memory map so admin edits become the source of
	// truth.
	if err := mcpHintsLoader.Load(); err != nil {
		log.Printf("Warning: failed to load hints from %s: %v", hintsLabel, err)
	}
	seedAIHintsDBFromFS(hintsFS, hintsLabel)
	if count, err := loadAIHintsFromDB(mcpHintsLoader); err != nil {
		log.Printf("Warning: failed to load hints from DB: %v (using %s)", err, hintsLabel)
	} else if count > 0 {
		log.Printf("Loaded %d AI hint rows from DB: %v", count, mcpHintsLoader.GetAllModels())
	} else {
		log.Printf("Loaded hints for models from %s: %v", hintsLabel, mcpHintsLoader.GetAllModels())
	}

	mcpModelAdapter = modeladapter.NewAdapter()
	mcpModelAdapter.SetHintsLoader(mcpHintsLoader)

	// Create MCP server
	mcpServer := server.NewMCPServer("safecast-mcp", "1.0.0")

	if db != nil {
		log.Println("Using existing PostgreSQL connection for MCP")
	}
	if duckDB != nil {
		log.Println("Using existing DuckDB connection for MCP analytics")
	}

	// Register MCP tools
	mcpserver.RegisterTools(func(tool mcpserver.ToolKey) {
		switch tool {
		case mcpserver.ToolPing:
			mcpServer.AddTool(
				mcp.NewTool("ping", mcp.WithDescription("Health check tool")),
				instrumentMCP("ping", func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return mcp.NewToolResultText("pong"), nil
				}),
			)
		case mcpserver.ToolQueryRadiation:
			mcpServer.AddTool(queryRadiationToolDef, instrumentMCP("query_radiation", handleQueryRadiation))
		case mcpserver.ToolSearchArea:
			mcpServer.AddTool(searchAreaToolDef, instrumentMCP("search_area", handleSearchArea))
		case mcpserver.ToolListTracks:
			mcpServer.AddTool(listTracksToolDef, instrumentMCP("list_tracks", handleListTracks))
		case mcpserver.ToolGetTrack:
			mcpServer.AddTool(getTrackToolDef, instrumentMCP("get_track", handleGetTrack))
		case mcpserver.ToolGetTrackOriginal:
			mcpServer.AddTool(getTrackOriginalToolDef, instrumentMCP("get_track_original", handleGetTrackOriginal))
		case mcpserver.ToolDeviceHistory:
			mcpServer.AddTool(deviceHistoryToolDef, instrumentMCP("device_history", handleDeviceHistory))
		case mcpserver.ToolGetSpectrum:
			mcpServer.AddTool(getSpectrumToolDef, instrumentMCP("get_spectrum", handleGetSpectrum))
		case mcpserver.ToolListSpectra:
			mcpServer.AddTool(listSpectraToolDef, instrumentMCP("list_spectra", handleListSpectra))
		case mcpserver.ToolRadiationInfo:
			mcpServer.AddTool(radiationInfoToolDef, instrumentMCP("radiation_info", handleRadiationInfo))
		case mcpserver.ToolDBInfo:
			mcpServer.AddTool(dbInfoToolDef, instrumentMCP("db_info", handleDBInfo))
		case mcpserver.ToolListSensors:
			mcpServer.AddTool(listSensorsToolDef, instrumentMCP("list_sensors", handleListSensors))
		case mcpserver.ToolSensorCurrent:
			mcpServer.AddTool(sensorCurrentToolDef, instrumentMCP("sensor_current", handleSensorCurrent))
		case mcpserver.ToolSensorHistory:
			mcpServer.AddTool(sensorHistoryToolDef, instrumentMCP("sensor_history", handleSensorHistory))
		case mcpserver.ToolQueryAnalytics:
			mcpServer.AddTool(queryAnalyticsToolDef, instrumentMCP("query_analytics", handleQueryAnalytics))
		case mcpserver.ToolRadiationStats:
			mcpServer.AddTool(radiationStatsToolDef, instrumentMCP("radiation_stats", handleRadiationStats))
		case mcpserver.ToolQueryExtremeReadings:
			mcpServer.AddTool(queryExtremeReadingsToolDef, instrumentMCP("query_extreme_readings", handleQueryExtremeReadings))
		case mcpserver.ToolTopUploaders:
			mcpServer.AddTool(topUploadersToolDef, instrumentMCP("top_uploaders", handleTopUploaders))
		case mcpserver.ToolSearchTracksByLocation:
			mcpServer.AddTool(searchTracksLocationToolDef, instrumentMCP("search_tracks_by_location", handleSearchTracksByLocation))
		case mcpserver.ToolTopTracksByDose:
			mcpServer.AddTool(topTracksToolDef, instrumentMCP("top_tracks_by_dose", handleTopTracksByDose))
		}
	})

	mcpServer.AddTool(geocodePlaceToolDef, instrumentMCP("geocode_place", handleGeocodePlace))

	log.Println("MCP tools registered")

	// MCP port configuration
	mcpPort := os.Getenv("MCP_PORT")
	if mcpPort == "" {
		mcpPort = "3333"
	}

	baseURL := os.Getenv("MCP_BASE_URL")
	if baseURL == "" {
		baseURL = fmt.Sprintf("http://localhost:%s", mcpPort)
	}

	mux := http.NewServeMux()
	mcpserver.RegisterTransports(mcpserver.TransportConfig{
		Mux:        mux,
		MCPServer:  mcpServer,
		BaseURL:    baseURL,
		Middleware: modeladapter.ModelDetectionMiddleware,
	})

	// Keep MCP listener and standalone MCP server route capabilities aligned:
	// expose the REST mirror /api/* endpoints on the MCP port as well.
	restHandler := &RESTHandler{}
	restHandler.registerAPIRoutes(mux)

	// Register Swagger docs
	registerSwaggerDocs(mux)

	logAutoApproveMode()

	// Web Chat routes
	apiKey := os.Getenv("ANTHROPIC_API_KEY")
	model := os.Getenv("CLAUDE_MODEL")
	if model == "" {
		model = "claude-sonnet-5-5"
	}
	mcpURL := fmt.Sprintf("http://localhost:%s/mcp-http", mcpPort)

	if apiKey != "" {
		chatLimits, chatMaxBody, chatOriginSecret := newChatLimiterFromEnv()
		chatHandler := withChatLimits(chatLimits, chatMaxBody, chatOriginSecret, handleWebChat(mcpURL, apiKey, model))
		registerCompanionRoutes(companionRoutesConfig{
			MainMux:     http.DefaultServeMux,
			MCPMux:      mux,
			ChatHandler: chatHandler,
		})
	} else {
		log.Println("AI chat disabled: ANTHROPIC_API_KEY not set")
	}

	log.Printf("MCP Server starting on port %s", mcpPort)
	log.Println("  SSE endpoint: /mcp/sse")
	log.Println("  Streamable HTTP endpoint: /mcp-http")
	log.Printf("  Hints source: %s", hintsLabel)
	log.Println("  REST API: /api/...")
	log.Println("  Swagger UI: /mcp-api/")

	// Start MCP server on separate port, wrapped with CORS middleware so browser
	// clients can call the MCP REST API from any origin.
	go func() {
		listenAddr := ":" + mcpPort
		log.Printf("MCP goroutine: starting listener on %s", listenAddr)
		if err := http.ListenAndServe(listenAddr, corsMiddleware(mux)); err != nil {
			log.Printf("ERROR: MCP server on port %s failed: %v", mcpPort, err)
		}
	}()
	log.Printf("MCP goroutine launched for port %s", mcpPort)
}

func instrumentMCP(
	name string,
	h func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error),
) func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		start := time.Now()

		userID := ""
		userEmail := ""
		if req.Params.Arguments != nil {
			if args, ok := req.Params.Arguments.(map[string]any); ok {
				if v, ok := args["user_id"].(string); ok {
					userID = v
				}
				if v, ok := args["user_email"].(string); ok {
					userEmail = v
				}
			}
		}

		res, err := h(ctx, req)

		if mcpModelAdapter != nil && res != nil {
			res = mcpModelAdapter.EnrichResult(ctx, res)
		}

		duration := time.Since(start)

		resultCount := 0
		if res != nil {
			resultCount = len(res.Content)
		}

		args := map[string]any{}
		if req.Params.Arguments != nil {
			if argsMap, ok := req.Params.Arguments.(map[string]any); ok {
				args = argsMap
			}
		}

		LogQueryAsync(name, args, resultCount, duration, "unified-server")

		logAISessionWithUser(
			name,
			"",
			duration.Milliseconds(),
			err,
			userID,
			userEmail,
		)

		return res, err
	}
}

// registerSwaggerDocs registers the Swagger UI at /mcp-api/
func registerSwaggerDocs(mux *http.ServeMux) {
	mapBaseForDocs := strings.TrimSpace(os.Getenv("MAP_BASE_URL"))
	if mapBaseForDocs == "" {
		if strings.TrimSpace(*domain) != "" {
			mapBaseForDocs = "https://" + strings.TrimSpace(*domain)
		} else {
			mapBaseForDocs = fmt.Sprintf("http://localhost:%d", *port)
		}
	}
	mapDocsURL := strings.TrimRight(mapBaseForDocs, "/") + "/map-api/"
	mcpserver.RegisterMCPDocs(mcpserver.DocsConfig{
		Mux:              mux,
		MapDocsURL:       mapDocsURL,
		IncludeAssistant: false,
		FaviconICO:       serveFavicon,
		Favicon16:        serveFavicon16,
		Favicon32:        serveFavicon32,
		ThemeCSS:         serveSwaggerTheme,
	})
}
