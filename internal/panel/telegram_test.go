package panel

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBot: a Bot API that answers getMe and keeps the sent messages.
type fakeBot struct {
	mu   sync.Mutex
	sent []map[string]any
}

func (f *fakeBot) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var in map[string]any
	json.Unmarshal(b, &in)
	switch {
	case strings.HasSuffix(r.URL.Path, "/getMe"):
		w.Write([]byte(`{"ok":true,"result":{"username":"test_bot"}}`))
	case strings.HasSuffix(r.URL.Path, "/sendMessage"):
		f.mu.Lock()
		f.sent = append(f.sent, in)
		f.mu.Unlock()
		w.Write([]byte(`{"ok":true,"result":{}}`))
	default:
		w.Write([]byte(`{"ok":false,"description":"no"}`))
	}
}

func TestTelegramForgot(t *testing.T) {
	dir := t.TempDir()
	u, _, err := LoadUsers(filepath.Join(dir, "users.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.Add("yur", false, false, nil); err != nil {
		t.Fatal(err)
	}
	tok := filepath.Join(dir, "tok")
	os.WriteFile(tok, []byte("123:abc\n"), 0o600)
	if _, err := NewTelegram(tok, "donoff.example", u); err == nil {
		t.Fatal("a public URL without https:// passed")
	}
	tg, err := NewTelegram(tok, "https://donoff.example/", u)
	if err != nil {
		t.Fatal(err)
	}
	fb := &fakeBot{}
	srv := httptest.NewServer(fb)
	defer srv.Close()
	tg.api = srv.URL
	ctx := context.Background()

	if _, err := tg.LinkURL("yur"); err == nil {
		t.Fatal("a link before getMe")
	}
	var me struct{ Username string }
	if err := tg.call(ctx, "getMe", struct{}{}, &me); err != nil {
		t.Fatal(err)
	}
	tg.bot = me.Username

	// no Telegram yet: nothing sent, the same answer
	if err := tg.Forgot(ctx, "yur"); err != nil || len(fb.sent) != 0 {
		t.Fatalf("forgot without Telegram: %v, sent %d", err, len(fb.sent))
	}
	link, err := tg.LinkURL("yur")
	if err != nil || !strings.HasPrefix(link, "https://t.me/test_bot?start=") {
		t.Fatalf("link %q %v", link, err)
	}
	code := strings.TrimPrefix(link, "https://t.me/test_bot?start=")
	if r := tg.handle(42, "/start wrong"); !strings.Contains(r, "устарела") {
		t.Fatalf("a wrong code: %q", r)
	}
	if r := tg.handle(42, "/start "+code); !strings.Contains(r, "привязан к пользователю yur") {
		t.Fatalf("link: %q", r)
	}
	if r := tg.handle(43, "/start "+code); !strings.Contains(r, "устарела") {
		t.Fatalf("the code twice: %q", r)
	}
	if err := tg.Forgot(ctx, "nobody"); err != nil || len(fb.sent) != 0 {
		t.Fatalf("no such user: %v, sent %d", err, len(fb.sent))
	}
	if err := tg.Forgot(ctx, "yur"); err != nil || len(fb.sent) != 1 {
		t.Fatalf("forgot: %v, sent %d", err, len(fb.sent))
	}
	m := fb.sent[0]
	text, _ := m["text"].(string)
	i := strings.Index(text, "https://donoff.example/invite?t=")
	if m["chat_id"] != float64(42) || i < 0 {
		t.Fatalf("message %v", m)
	}
	reset := strings.Fields(text[i+len("https://donoff.example/invite?t="):])[0]
	if u.InviteUser(reset) != "yur" {
		t.Fatal("the reset link does not work")
	}
	if x := u.find("yur"); time.Until(x.InviteUntil) > resetTTL {
		t.Fatal("the reset link lives longer than 30 minutes")
	}
	// again at once: no second message
	tg.Forgot(ctx, "yur")
	if len(fb.sent) != 1 {
		t.Fatal("a second message within the pause")
	}
	for range forgotPerMin {
		tg.Forgot(ctx, "x")
	}
	if err := tg.Forgot(ctx, "yur"); err != ErrLoginLimit {
		t.Fatalf("no limit: %v", err)
	}
	// the chat moves to another user; unlink
	u.Add("dima", true, true, nil)
	if err := u.SetTelegram("dima", 42); err != nil || u.find("yur").Telegram != 0 {
		t.Fatal("one chat linked to two users")
	}
	u.SetTelegram("dima", 0)
	if u.find("dima").Telegram != 0 {
		t.Fatal("not unlinked")
	}
}

// The token must not reach an error text (it goes to the log).
func TestTelegramErrorHidesToken(t *testing.T) {
	tg := &Telegram{token: "123:secret", api: "http://127.0.0.1:1", cli: &http.Client{Timeout: time.Second}}
	err := tg.call(context.Background(), "getMe", struct{}{}, nil)
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("error %v", err)
	}
}
