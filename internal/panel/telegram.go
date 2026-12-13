package panel

// The Telegram bot of the panel, for a forgotten password: a user links their Telegram once
// (a button on the page gives a t.me/<bot>?start=<code> link, the bot gets "/start <code>"), then
// "Забыл пароль" on the login page sends a one-time link to set a new password to that chat.
// The bot reads its updates by long polling (no webhook, no open port). The token never goes
// to the log: errors of the HTTP client carry the URL with it, so only their cause is logged.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	tgLinkTTL    = 10 * time.Minute // the t.me link of the page
	resetTTL     = 30 * time.Minute // the reset link sent to Telegram
	forgotPause  = 2 * time.Minute  // one reset message per user this often
	forgotPerMin = 10               // reset requests a minute, for all together
)

type Telegram struct {
	token string
	base  string // public address of the page, https://donoff.example (the links in the messages)
	users *Users
	api   string // https://api.telegram.org (tests: a local server)
	cli   *http.Client

	mu     sync.Mutex
	bot    string               // username of the bot, from getMe
	codes  map[string]tgCode    // link code -> user
	sent   map[string]time.Time // user -> last reset message
	asked  []time.Time          // reset requests of the last minute
	offset int64
}

type tgCode struct {
	name  string
	until time.Time
}

// NewTelegram reads the bot token from tokenFile; base is the public address of the page.
func NewTelegram(tokenFile, base string, u *Users) (*Telegram, error) {
	b, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, err
	}
	tok := strings.TrimSpace(string(b))
	if !strings.Contains(tok, ":") || strings.ContainsAny(tok, " /\n") {
		return nil, fmt.Errorf("%s: not a bot token", tokenFile)
	}
	pu, err := url.Parse(base)
	if err != nil || (pu.Scheme != "https" && pu.Scheme != "http") || pu.Host == "" {
		return nil, fmt.Errorf("--public-url %q: need https://host of the page", base)
	}
	return &Telegram{token: tok, base: strings.TrimRight(base, "/"), users: u, api: "https://api.telegram.org",
		cli: &http.Client{Timeout: 70 * time.Second}, codes: map[string]tgCode{}, sent: map[string]time.Time{}}, nil
}

// call: one Bot API method; out gets "result".
func (t *Telegram) call(ctx context.Context, method string, in, out any) error {
	b, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, "POST", t.api+"/bot"+t.token+"/"+method, bytes.NewReader(b))
	if err != nil {
		return errors.New(method + ": bad request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.cli.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the URL: it holds the token
		}
		return fmt.Errorf("%s: %w", method, err)
	}
	defer resp.Body.Close()
	var r struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return fmt.Errorf("%s: HTTP %d", method, resp.StatusCode)
	}
	if !r.OK {
		return fmt.Errorf("%s: %s", method, r.Description)
	}
	if out != nil {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

func (t *Telegram) send(ctx context.Context, chat int64, text string) error {
	return t.call(ctx, "sendMessage", map[string]any{"chat_id": chat, "text": text, "link_preview_options": map[string]bool{"is_disabled": true}}, nil)
}

// Bot: the username of the bot ("" until getMe answered).
func (t *Telegram) Bot() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.bot
}

// Run reads the updates until ctx is done.
func (t *Telegram) Run(ctx context.Context) {
	for ctx.Err() == nil {
		var me struct{ Username string }
		if err := t.call(ctx, "getMe", struct{}{}, &me); err != nil {
			log.Printf("telegram: %v", err)
			sleep(ctx, 30*time.Second)
			continue
		}
		t.mu.Lock()
		t.bot = me.Username
		t.mu.Unlock()
		log.Printf("telegram: bot @%s", me.Username)
		break
	}
	for ctx.Err() == nil {
		if err := t.poll(ctx); err != nil && ctx.Err() == nil {
			log.Printf("telegram: %v", err)
			sleep(ctx, 10*time.Second)
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

type tgUpdate struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		Text string `json:"text"`
		Chat struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
		} `json:"chat"`
	} `json:"message"`
}

func (t *Telegram) poll(ctx context.Context) error {
	var ups []tgUpdate
	if err := t.call(ctx, "getUpdates", map[string]any{"offset": t.offset, "timeout": 50, "allowed_updates": []string{"message"}}, &ups); err != nil {
		return err
	}
	for _, up := range ups {
		t.offset = up.UpdateID + 1
		if m := up.Message; m != nil && m.Chat.Type == "private" {
			if reply := t.handle(m.Chat.ID, m.Text); reply != "" {
				if err := t.send(ctx, m.Chat.ID, reply); err != nil {
					log.Printf("telegram: %v", err)
				}
			}
		}
	}
	return nil
}

// handle: the answer of the bot to a message of a private chat.
func (t *Telegram) handle(chat int64, text string) string {
	cmd, arg, _ := strings.Cut(strings.TrimSpace(text), " ")
	if cmd != "/start" || arg == "" {
		return "Это бот панели donoff: сюда приходит ссылка для нового пароля, если вы его забыли. " +
			"Чтобы привязать Telegram, войдите в панель и нажмите «Telegram» рядом со своим именем."
	}
	t.mu.Lock()
	c, ok := t.codes[strings.TrimSpace(arg)]
	delete(t.codes, strings.TrimSpace(arg))
	t.mu.Unlock()
	if !ok || time.Now().After(c.until) {
		return "Ссылка устарела. Нажмите «Telegram» в панели ещё раз."
	}
	if err := t.users.SetTelegram(c.name, chat); err != nil {
		return "Не получилось: " + err.Error()
	}
	log.Printf("telegram: linked to %q", c.name)
	return fmt.Sprintf("Telegram привязан к пользователю %s панели donoff. Если забудете пароль, нажмите «Забыл пароль» на странице входа — ссылка придёт сюда.", c.name)
}

// LinkURL: the t.me link that links the chat of whoever opens it to the user.
func (t *Telegram) LinkURL(name string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.bot == "" {
		return "", errors.New("the bot is not ready yet, try in a minute")
	}
	now := time.Now()
	for k, c := range t.codes {
		if now.After(c.until) {
			delete(t.codes, k)
		}
	}
	code := randHex(12)
	t.codes[code] = tgCode{name: name, until: now.Add(tgLinkTTL)}
	return "https://t.me/" + t.bot + "?start=" + code, nil
}

// Forgot sends the reset link to the Telegram of the user, when one is linked. It says nothing
// about the user to the caller: nil also for a user without Telegram or a name that does not exist.
func (t *Telegram) Forgot(ctx context.Context, name string) error {
	now := time.Now()
	t.mu.Lock()
	cut := now.Add(-time.Minute)
	for len(t.asked) > 0 && t.asked[0].Before(cut) {
		t.asked = t.asked[1:]
	}
	if len(t.asked) >= forgotPerMin {
		t.mu.Unlock()
		return ErrLoginLimit
	}
	t.asked = append(t.asked, now)
	if now.Sub(t.sent[name]) < forgotPause {
		t.mu.Unlock()
		return nil
	}
	t.mu.Unlock()
	tok, chat := t.users.ResetLink(name, resetTTL)
	if tok == "" {
		return nil
	}
	t.mu.Lock()
	t.sent[name] = now
	t.mu.Unlock()
	log.Printf("telegram: reset link for %q", name)
	return t.send(ctx, chat, fmt.Sprintf("Новый пароль для %s в панели donoff: %s/invite?t=%s\nСсылка одноразовая, действует 30 минут. Старый пароль работает, пока не задан новый. Если вы не просили — просто не открывайте её.", name, t.base, tok))
}
