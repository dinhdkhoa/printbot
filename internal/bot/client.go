package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxTelegramFileBytes = 20 << 20 // 20 MiB Telegram Bot API limit

// Client speaks Telegram Bot API HTTP endpoints over a configurable base URL.
type Client struct {
	apiBase    string
	token      string
	httpClient *http.Client
}

// NewClient constructs a Telegram Bot API client.
func NewClient(apiBase, token string, httpClient *http.Client) (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(apiBase), "/")
	if base == "" {
		return nil, errors.New("telegram api base URL is required")
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("telegram bot token is required")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	return &Client{
		apiBase:    base,
		token:      token,
		httpClient: httpClient,
	}, nil
}

type apiEnvelope[T any] struct {
	OK          bool   `json:"ok"`
	Result      T      `json:"result"`
	ErrorCode   int    `json:"error_code"`
	Description string `json:"description"`
}

// GetMe verifies the bot token and returns bot identity information.
func (c *Client) GetMe(ctx context.Context) (User, error) {
	var out User
	if err := c.callJSON(ctx, "getMe", nil, &out); err != nil {
		return User{}, err
	}
	return out, nil
}

// GetChatMember returns membership information for a user in a chat.
func (c *Client) GetChatMember(ctx context.Context, chatID, userID int64) (ChatMember, error) {
	payload := map[string]any{
		"chat_id": chatID,
		"user_id": userID,
	}
	var out ChatMember
	if err := c.callJSON(ctx, "getChatMember", payload, &out); err != nil {
		return ChatMember{}, err
	}
	return out, nil
}

// GetUpdates long-polls Telegram for new updates starting at offset.
func (c *Client) GetUpdates(ctx context.Context, offset int64, timeoutSec int) ([]Update, error) {
	payload := map[string]any{
		"offset":          offset,
		"timeout":         timeoutSec,
		"allowed_updates": []string{"message", "callback_query"},
	}
	var out []Update
	if err := c.callJSON(ctx, "getUpdates", payload, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetFile resolves a file_id into a downloadable file_path.
func (c *Client) GetFile(ctx context.Context, fileID string) (File, error) {
	var out File
	err := c.callJSON(ctx, "getFile", map[string]any{"file_id": fileID}, &out)
	return out, err
}

// DownloadFile downloads a file from Telegram's file endpoint up to 20 MiB.
func (c *Client) DownloadFile(ctx context.Context, filePath string) ([]byte, error) {
	u := fmt.Sprintf("%s/file/bot%s/%s", c.apiBase, c.token, strings.TrimLeft(filePath, "/"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("download file HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTelegramFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxTelegramFileBytes {
		return nil, fmt.Errorf("file exceeds %d byte Telegram limit", maxTelegramFileBytes)
	}
	return data, nil
}

// SendPhoto uploads a PNG preview image with optional caption and inline keyboard.
func (c *Client) SendPhoto(ctx context.Context, chatID int64, replyToMsgID int, pngBytes []byte, fileName, caption string, markup *InlineKeyboardMarkup) (Message, error) {
	fields := map[string]string{
		"chat_id": strconv.FormatInt(chatID, 10),
	}
	if replyToMsgID > 0 {
		fields["reply_to_message_id"] = strconv.Itoa(replyToMsgID)
	}
	if caption != "" {
		fields["caption"] = caption
	}
	if fileName == "" {
		fileName = "preview.png"
	}
	return c.postMultipartPhoto(ctx, "sendPhoto", fields, "photo", fileName, pngBytes, markup)
}

// EditMessageMedia replaces the preview photo, caption, and inline keyboard on an existing message.
func (c *Client) EditMessageMedia(ctx context.Context, chatID int64, messageID int, pngBytes []byte, fileName, caption string, markup *InlineKeyboardMarkup) (Message, error) {
	if fileName == "" {
		fileName = "preview.png"
	}
	mediaJSON, err := json.Marshal(InputMediaPhoto{
		Type:    "photo",
		Media:   "attach://media",
		Caption: caption,
	})
	if err != nil {
		return Message{}, err
	}
	fields := map[string]string{
		"chat_id":    strconv.FormatInt(chatID, 10),
		"message_id": strconv.Itoa(messageID),
		"media":      string(mediaJSON),
	}
	return c.postMultipartPhoto(ctx, "editMessageMedia", fields, "media", fileName, pngBytes, markup)
}

// EditMessageReplyMarkup updates only the inline keyboard on an existing message.
func (c *Client) EditMessageReplyMarkup(ctx context.Context, chatID int64, messageID int, markup *InlineKeyboardMarkup) (Message, error) {
	payload := map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
	}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	var out Message
	err := c.callJSON(ctx, "editMessageReplyMarkup", payload, &out)
	return out, err
}

func (c *Client) postMultipartPhoto(ctx context.Context, method string, fields map[string]string, fileField, fileName string, pngBytes []byte, markup *InlineKeyboardMarkup) (Message, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	if markup != nil {
		mb, err := json.Marshal(markup)
		if err != nil {
			return Message{}, err
		}
		_ = mw.WriteField("reply_markup", string(mb))
	}
	part, err := mw.CreateFormFile(fileField, fileName)
	if err != nil {
		return Message{}, err
	}
	if _, err := part.Write(pngBytes); err != nil {
		return Message{}, err
	}
	if err := mw.Close(); err != nil {
		return Message{}, err
	}

	u := fmt.Sprintf("%s/bot%s/%s", c.apiBase, c.token, method)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, &body)
	if err != nil {
		return Message{}, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	var out Message
	if err := c.doAPIRequest(req, &out); err != nil {
		return Message{}, err
	}
	return out, nil
}

// SendMessage posts a text message (optionally replying to a message and attaching a keyboard).
func (c *Client) SendMessage(ctx context.Context, chatID int64, replyToMsgID int, text string, markup *InlineKeyboardMarkup) (Message, error) {
	payload := map[string]any{
		"chat_id": chatID,
		"text":    text,
	}
	if replyToMsgID > 0 {
		payload["reply_to_message_id"] = replyToMsgID
	}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	var out Message
	err := c.callJSON(ctx, "sendMessage", payload, &out)
	return out, err
}

// AnswerCallbackQuery acknowledges an inline keyboard callback tap.
func (c *Client) AnswerCallbackQuery(ctx context.Context, callbackQueryID, text string, showAlert bool) error {
	payload := map[string]any{
		"callback_query_id": callbackQueryID,
		"text":              text,
		"show_alert":        showAlert,
	}
	var ok bool
	return c.callJSON(ctx, "answerCallbackQuery", payload, &ok)
}

func (c *Client) callJSON(ctx context.Context, method string, payload any, out any) error {
	var body io.Reader
	httpMethod := http.MethodGet
	if payload != nil {
		httpMethod = http.MethodPost
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	u := fmt.Sprintf("%s/bot%s/%s", c.apiBase, c.token, method)
	req, err := http.NewRequestWithContext(ctx, httpMethod, u, body)
	if err != nil {
		return err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.doAPIRequest(req, out)
}

func (c *Client) doAPIRequest(req *http.Request, out any) error {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("telegram %s: %w", req.URL.Path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("read telegram response: %w", err)
	}

	var env apiEnvelope[json.RawMessage]
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("decode telegram response (HTTP %d): %w", resp.StatusCode, err)
	}
	if !env.OK {
		return fmt.Errorf("telegram API error %d: %s", env.ErrorCode, env.Description)
	}
	if out != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("decode telegram result: %w", err)
		}
	}
	return nil
}
