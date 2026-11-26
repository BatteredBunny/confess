package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const integrationTimeout = 5 * time.Second

type integrationApp struct {
	*Application
	server *httptest.Server
	client *http.Client
}

func newIntegrationApp(t *testing.T, cfg config) *integrationApp {
	t.Helper()
	cfg.databasePath = filepath.Join(t.TempDir(), "confess.db")
	cfg.staticPath = "../static"
	cfg.trustedProxy = "127.0.0.1"
	app := &Application{config: cfg}
	require.NoError(t, app.setupDatabase())
	sqlDB, err := app.db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	app.setupWebsocket()
	t.Cleanup(func() { require.NoError(t, app.ws.Close()) })
	app.setupRouter()

	server := httptest.NewServer(app.router)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = integrationTimeout
	return &integrationApp{Application: app, server: server, client: client}
}

func (app *integrationApp) postJSON(t *testing.T, path, body, clientIP string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, app.server.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if clientIP != "" {
		req.Header.Set("X-Forwarded-For", clientIP)
	}
	res, err := app.client.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, data
}

func (app *integrationApp) submit(t *testing.T, text string, public bool, background string) int {
	t.Helper()
	body, err := json.Marshal(confessInput{Confession: text, Public: public, Background: background})
	require.NoError(t, err)
	status, _ := app.postJSON(t, "/api/confess", string(body), "")
	return status
}

func (app *integrationApp) connect(t *testing.T) (*websocket.Conn, initialDataEvent) {
	t.Helper()
	dialer := websocket.Dialer{HandshakeTimeout: integrationTimeout}
	conn, res, err := dialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(app.server.URL, "http")+"/ws", nil)
	if res != nil && err != nil {
		res.Body.Close()
	}
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	var initial initialDataEvent
	readEvent(t, conn, 0, &initial)
	return conn, initial
}

func readEvent(t *testing.T, conn *websocket.Conn, wantType int, event any) []byte {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(integrationTimeout)))
	kind, data, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, websocket.TextMessage, kind)
	var header struct {
		Type *int `json:"type"`
	}
	require.NoError(t, json.Unmarshal(data, &header))
	require.NotNil(t, header.Type)
	require.Equal(t, wantType, *header.Type, "%s", data)
	require.NoError(t, json.Unmarshal(data, event))
	return data
}

func seedConfession(t *testing.T, db *gorm.DB, text string, public bool, createdAt time.Time) confession {
	t.Helper()
	record := confession{
		Model:      gorm.Model{CreatedAt: createdAt},
		Confession: text,
		Public:     public,
		Background: "fox.png",
	}
	require.NoError(t, db.Create(&record).Error)
	return record
}

func TestIntegrationConfessionVisibility(t *testing.T) {
	app := newIntegrationApp(t, config{})
	first, initial := app.connect(t)
	require.Empty(t, initial.Confessions)
	second, initial := app.connect(t)
	require.Empty(t, initial.Confessions)

	require.Equal(t, http.StatusOK, app.submit(t, "  public confession  ", true, "fox.png"))
	var public confession
	require.NoError(t, app.db.Where("confession = ?", "public confession").First(&public).Error)
	require.True(t, public.Public)
	require.Equal(t, "fox.png", public.Background)
	require.NotEmpty(t, public.IpAddress)
	for _, conn := range []*websocket.Conn{first, second} {
		var event confessionEvent
		data := readEvent(t, conn, 1, &event)
		require.Equal(t, public.ID, event.ID)
		require.Equal(t, public.Confession, event.Confession)
		require.Equal(t, public.Background, event.Background)
		require.True(t, public.CreatedAt.Equal(event.Date))
		require.Equal(t, map[string]int{}, event.Reactions)
		require.NotContains(t, string(data), public.IpAddress)
	}

	require.Equal(t, http.StatusOK, app.submit(t, "private confession", false, ""))
	var private confession
	require.NoError(t, app.db.Where("confession = ?", "private confession").First(&private).Error)
	require.False(t, private.Public)
	// The next event on each connection must be the public submission.
	require.Equal(t, http.StatusOK, app.submit(t, "next public confession", true, ""))
	for _, conn := range []*websocket.Conn{first, second} {
		var event confessionEvent
		readEvent(t, conn, 1, &event)
		require.Equal(t, "next public confession", event.Confession)
	}
	_, snapshot := app.connect(t)
	require.Len(t, snapshot.Confessions, 2)
	require.Equal(t, "next public confession", snapshot.Confessions[0].Confession)
	require.Equal(t, public.ID, snapshot.Confessions[1].ID)
}

func TestIntegrationReactionLifecycle(t *testing.T) {
	app := newIntegrationApp(t, config{behindReverseProxy: true})
	first, _ := app.connect(t)
	second, _ := app.connect(t)
	require.Equal(t, http.StatusOK, app.submit(t, "react here", true, ""))
	var posted confessionEvent
	readEvent(t, first, 1, &posted)
	var other confessionEvent
	readEvent(t, second, 1, &other)
	require.Equal(t, posted.ID, other.ID)

	path := fmt.Sprintf("/api/react/%d", posted.ID)
	for _, step := range []struct {
		ip        string
		activeIPs []string
	}{
		{ip: "192.0.2.1", activeIPs: []string{"192.0.2.1"}},
		{ip: "192.0.2.2", activeIPs: []string{"192.0.2.1", "192.0.2.2"}},
		{ip: "192.0.2.1", activeIPs: []string{"192.0.2.2"}},
		{ip: "192.0.2.2"},
	} {
		want := map[string]int{}
		if len(step.activeIPs) > 0 {
			want["❤️"] = len(step.activeIPs)
		}
		status, body := app.postJSON(t, path, `{"emoji":"❤️"}`, step.ip)
		require.Equal(t, http.StatusOK, status, "%s", body)
		var response struct {
			Reactions map[string]int `json:"reactions"`
		}
		require.NoError(t, json.Unmarshal(body, &response))
		require.Equal(t, want, response.Reactions)

		var rows []reaction
		require.NoError(t, app.db.Where("confession_id = ?", posted.ID).Order("ip_address").Find(&rows).Error)
		require.Len(t, rows, len(step.activeIPs))
		for i, row := range rows {
			require.Equal(t, step.activeIPs[i], row.IpAddress)
			require.Equal(t, "❤️", row.Emoji)
		}
		for _, conn := range []*websocket.Conn{first, second} {
			var update reactionEvent
			readEvent(t, conn, 2, &update)
			require.Equal(t, posted.ID, update.ConfessionID)
			require.Equal(t, want, update.Reactions)
		}

		_, snapshot := app.connect(t)
		require.Len(t, snapshot.Confessions, 1)
		require.Equal(t, posted.ID, snapshot.Confessions[0].ID)
		require.Equal(t, want, snapshot.Confessions[0].Reactions)
	}
}

func TestIntegrationInitialFeed(t *testing.T) {
	app := newIntegrationApp(t, config{})
	now := time.Now().UTC()
	var recent []confession
	for age := 1; age <= 6; age++ {
		row := seedConfession(t, app.db, fmt.Sprintf("public %d", age), true, now.Add(-time.Duration(age)*time.Hour))
		recent = append(recent, row)
	}
	seedConfession(t, app.db, "private", false, now)
	seedConfession(t, app.db, "old", true, now.Add(-8*24*time.Hour))
	reactions := []reaction{
		{ConfessionID: recent[0].ID, Emoji: "🐈", IpAddress: "192.0.2.1"},
		{ConfessionID: recent[0].ID, Emoji: "🐈", IpAddress: "192.0.2.2"},
		{ConfessionID: recent[0].ID, Emoji: "❤️", IpAddress: "192.0.2.1"},
	}
	require.NoError(t, app.db.Create(&reactions).Error)

	_, snapshot := app.connect(t)
	require.Len(t, snapshot.Confessions, 5)
	for i, item := range snapshot.Confessions {
		require.Equal(t, recent[i].ID, item.ID)
		require.Equal(t, recent[i].Confession, item.Confession)
		require.Equal(t, recent[i].Background, item.Background)
		require.True(t, recent[i].CreatedAt.Equal(item.Date))
	}
	require.Equal(t, map[string]int{"🐈": 2, "❤️": 1}, snapshot.Confessions[0].Reactions)
	require.Equal(t, map[string]int{}, snapshot.Confessions[1].Reactions)

	// Drop below the feed limit so an unfiltered old record would be visible.
	require.NoError(t, app.db.Delete(recent[:5]).Error)
	_, snapshot = app.connect(t)
	require.Len(t, snapshot.Confessions, 1)
	require.Equal(t, recent[5].ID, snapshot.Confessions[0].ID)
}

func TestIntegrationConfessionValidation(t *testing.T) {
	app := newIntegrationApp(t, config{})
	for _, tc := range []struct {
		name string
		body string
	}{
		{"malformed JSON", "{"},
		{"blank", `{"confession":" \t "}`},
		{"invalid background", `{"confession":"hello","background":"missing.png"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := app.postJSON(t, "/api/confess", tc.body, "")
			require.Equal(t, http.StatusBadRequest, status, "%s", body)
		})
	}
	const byteLimit = 500
	require.Equal(t, http.StatusBadRequest, app.submit(t, strings.Repeat("a", byteLimit+1), false, ""))
	atLimit := strings.Repeat("é", byteLimit/2)
	require.Equal(t, http.StatusBadRequest, app.submit(t, atLimit+"a", false, ""))
	var count int64
	require.NoError(t, app.db.Model(&confession{}).Count(&count).Error)
	require.Zero(t, count)
	for _, text := range []string{strings.Repeat("a", byteLimit), atLimit} {
		require.Equal(t, http.StatusOK, app.submit(t, text, false, ""))
		var row confession
		require.NoError(t, app.db.Where("confession = ?", text).First(&row).Error)
		require.Equal(t, byteLimit, len(row.Confession))
	}
}

func TestIntegrationReactionValidation(t *testing.T) {
	app := newIntegrationApp(t, config{behindReverseProxy: true})
	now := time.Now()
	current := seedConfession(t, app.db, "current", true, now)
	private := seedConfession(t, app.db, "private", false, now)
	expired := seedConfession(t, app.db, "expired", true, now.Add(-8*24*time.Hour))
	path := func(id uint) string { return fmt.Sprintf("/api/react/%d", id) }
	const valid = `{"emoji":"❤️"}`
	for _, tc := range []struct {
		name, path, body string
		status           int
	}{
		{"invalid ID", "/api/react/invalid", valid, http.StatusBadRequest},
		{"malformed JSON", path(current.ID), "{", http.StatusBadRequest},
		{"invalid emoji", path(current.ID), `{"emoji":"?"}`, http.StatusBadRequest},
		{"unknown confession", path(expired.ID + 1), valid, http.StatusNotFound},
		{"private confession", path(private.ID), valid, http.StatusNotFound},
		{"expired confession", path(expired.ID), valid, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := app.postJSON(t, tc.path, tc.body, "")
			require.Equal(t, tc.status, status, "%s", body)
		})
	}
	var count int64
	require.NoError(t, app.db.Unscoped().Model(&reaction{}).Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, app.db.Model(&confession{}).Count(&count).Error)
	require.EqualValues(t, 3, count)

	rows := make([]reaction, MaxReactionsPerConfession)
	for i := range rows {
		rows[i] = reaction{ConfessionID: current.ID, Emoji: "❤️", IpAddress: fmt.Sprintf("192.0.2.%d", i+1)}
	}
	require.NoError(t, app.db.Create(&rows).Error)
	status, body := app.postJSON(t, path(current.ID), valid, "198.51.100.1")
	require.Equal(t, http.StatusTooManyRequests, status, "%s", body)
	var unchanged []reaction
	require.NoError(t, app.db.Unscoped().Order("id").Find(&unchanged).Error)
	require.Len(t, unchanged, len(rows))
	for i, row := range unchanged {
		require.Equal(t, rows[i].ID, row.ID)
		require.Equal(t, rows[i].IpAddress, row.IpAddress)
		require.Equal(t, rows[i].Emoji, row.Emoji)
		require.False(t, row.DeletedAt.Valid)
	}

	status, body = app.postJSON(t, path(current.ID), valid, rows[0].IpAddress)
	require.Equal(t, http.StatusOK, status, "%s", body)
	require.JSONEq(t, fmt.Sprintf(`{"reactions":{"❤️":%d}}`, MaxReactionsPerConfession-1), string(body))
	require.NoError(t, app.db.Model(&reaction{}).Count(&count).Error)
	require.EqualValues(t, MaxReactionsPerConfession-1, count)
}

func TestIntegrationNtfyDelivery(t *testing.T) {
	type notification struct{ method, path, title, body string }
	received := make(chan notification, 2)
	ntfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read ntfy request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case received <- notification{r.Method, r.URL.Path, r.Header.Get("Title"), string(body)}:
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unexpected additional ntfy request")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(ntfy.Close)

	app := newIntegrationApp(t, config{ntfyUrl: ntfy.URL + "/confessions"})
	for _, tc := range []struct {
		text, title string
		public      bool
	}{
		{"public notification", "New confession from 127.0.0.1", true},
		{"private notification", "New private confession", false},
	} {
		require.Equal(t, http.StatusOK, app.submit(t, " "+tc.text+" ", tc.public, ""))
		select {
		case actual := <-received:
			require.Equal(t, notification{http.MethodPost, "/confessions", tc.title, tc.text}, actual)
		default:
			t.Fatal("missing ntfy request after confession completed")
		}
	}
	require.Empty(t, received)
}

func TestIntegrationNtfyTransportFailure(t *testing.T) {
	// Close the connection before writing an HTTP response to produce a transport error.
	attempted := make(chan struct{}, 1)
	ntfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack ntfy connection: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		defer conn.Close()
		select {
		case attempted <- struct{}{}:
		default:
			t.Error("unexpected retry of failed ntfy POST")
		}
	}))
	t.Cleanup(ntfy.Close)
	app := newIntegrationApp(t, config{ntfyUrl: ntfy.URL})
	client, _ := app.connect(t)
	require.Equal(t, http.StatusOK, app.submit(t, "public during ntfy failure", true, ""))
	select {
	case <-attempted:
	default:
		t.Fatal("missing ntfy request")
	}
	var row confession
	require.NoError(t, app.db.Where("confession = ?", "public during ntfy failure").First(&row).Error)
	var event confessionEvent
	readEvent(t, client, 1, &event)
	require.Equal(t, row.ID, event.ID)
	require.Equal(t, row.Confession, event.Confession)
}
