package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"

	"github.com/sirajju/whatsapp-bot-with-ai/internal/config"
	"github.com/sirajju/whatsapp-bot-with-ai/internal/router"
)

// Signals skill — thin HTTP client for the signalhunter service
// (github.com/sirajju/signalhunter). HTTP-only; alerter subscribes to MQTT.

const signalsDefaultURL = "http://127.0.0.1:8767"

var signalsHTTP = &http.Client{Timeout: 7 * time.Second}

func signalsURL() string {
	if v := strings.TrimRight(os.Getenv("SIGNALS_API_URL"), "/"); v != "" {
		return v
	}
	return signalsDefaultURL
}

func signalsToken() string { return os.Getenv("SIGNALS_API_TOKEN") }

func signalsReq(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, signalsURL()+path, rdr)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if t := signalsToken(); t != "" {
		req.Header.Set("Authorization", "Bearer "+t)
	}
	return signalsHTTP.Do(req)
}

func signalsGet(ctx context.Context, path string, out any) error {
	resp, err := signalsReq(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("signals: %s — %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func signalsPost(ctx context.Context, path string, body any) error {
	resp, err := signalsReq(ctx, http.MethodPost, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("signals: %s — %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return nil
}

// --- payload types ---------------------------------------------------------

type signalRow struct {
	ID          int64    `json:"id"`
	SourceKind  string   `json:"source_kind"`
	SourceName  string   `json:"source_name"`
	Title       string   `json:"title"`
	URL         string   `json:"url"`
	Category    string   `json:"category"`
	Score       float64  `json:"score"`
	Popularity  int64    `json:"popularity"`
	Status      string   `json:"status"`
	Bookmarked  bool     `json:"bookmarked"`
	Matches     []string `json:"matches,omitempty"`
	CollectedAt int64    `json:"collected_at"`
}

type signalDetail struct {
	signalRow
	Body    string `json:"body"`
	Author  string `json:"author"`
	Notes   string `json:"notes"`
}

// --- !signals [--category X] [--min N] [limit] -----------------------------
//
// Default: latest 10 signals with score > 0, ordered by collected time.
func Signals() router.Handler {
	return func(ctx context.Context, env *router.Env) error {
		if !env.IsOwner {
			return sendText(ctx, env.Cli, env.Chat, "owner only")
		}
		q := url.Values{}
		q.Set("limit", "10")
		q.Set("min_score", "0.5")
		cat := ""
		for i, a := range env.Args {
			_ = i
			switch {
			case strings.HasPrefix(a, "cat="):
				cat = strings.TrimPrefix(a, "cat=")
			case strings.HasPrefix(a, "min="):
				q.Set("min_score", strings.TrimPrefix(a, "min="))
			case a == "all":
				q.Del("min_score")
			default:
				// Treat bare numeric as limit.
				if _, err := time.ParseDuration(a + "s"); err == nil {
					q.Set("limit", a)
				}
			}
		}
		if cat != "" {
			q.Set("category", cat)
		}
		var rows []signalRow
		if err := signalsGet(ctx, "/api/signals?"+q.Encode(), &rows); err != nil {
			return sendText(ctx, env.Cli, env.Chat, "signals: "+err.Error())
		}
		if len(rows) == 0 {
			return sendText(ctx, env.Cli, env.Chat, "no signals above threshold.")
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%d signal(s):\n", len(rows))
		for _, s := range rows {
			fmt.Fprintf(&b, "#%d [%.1f %s] %s\n", s.ID, s.Score, catShort(s.Category), truncate(s.Title, 70))
		}
		b.WriteString("\n!signal <id> for details, !bookmark <id>, !opp <id>")
		return sendText(ctx, env.Cli, env.Chat, strings.TrimRight(b.String(), "\n"))
	}
}

// --- !signal <id> ----------------------------------------------------------

func SignalDetail() router.Handler {
	return func(ctx context.Context, env *router.Env) error {
		if !env.IsOwner {
			return sendText(ctx, env.Cli, env.Chat, "owner only")
		}
		if len(env.Args) < 1 {
			return sendText(ctx, env.Cli, env.Chat, "usage: "+env.Cfg.Prefix+"signal <id>")
		}
		id := env.Args[0]
		var d signalDetail
		if err := signalsGet(ctx, "/api/signal/"+id, &d); err != nil {
			return sendText(ctx, env.Cli, env.Chat, "signals: "+err.Error())
		}
		var b strings.Builder
		fmt.Fprintf(&b, "#%d — %s\n", d.ID, d.Title)
		fmt.Fprintf(&b, "%s/%s · score %.2f · %s\n", d.SourceKind, d.SourceName, d.Score, d.Category)
		if d.Author != "" {
			fmt.Fprintf(&b, "by %s\n", d.Author)
		}
		fmt.Fprintf(&b, "%s\n", d.URL)
		if len(d.Matches) > 0 {
			fmt.Fprintf(&b, "matches: %s\n", strings.Join(d.Matches, ", "))
		}
		if d.Notes != "" {
			fmt.Fprintf(&b, "notes: %s\n", d.Notes)
		}
		if d.Body != "" {
			fmt.Fprintf(&b, "\n%s\n", truncate(d.Body, 500))
		}
		fmt.Fprintf(&b, "\nstatus: %s%s", d.Status, bookmarkFlag(d.Bookmarked))
		return sendText(ctx, env.Cli, env.Chat, strings.TrimRight(b.String(), "\n"))
	}
}

// --- !bookmark <id>  /  !dismiss <id>  /  !opp <id> --------------------

func SignalBookmark() router.Handler {
	return simpleAction(func(ctx context.Context, id string) error {
		return signalsPost(ctx, "/api/signal/"+id+"/bookmark", map[string]bool{"on": true})
	}, "bookmarked")
}

func SignalDismiss() router.Handler {
	return simpleAction(func(ctx context.Context, id string) error {
		return signalsPost(ctx, "/api/signal/"+id+"/status", map[string]string{"status": "dismissed"})
	}, "dismissed")
}

func SignalPromote() router.Handler {
	return simpleAction(func(ctx context.Context, id string) error {
		return signalsPost(ctx, "/api/signal/"+id+"/promote", nil)
	}, "promoted to opportunity")
}

func simpleAction(fn func(ctx context.Context, id string) error, verb string) router.Handler {
	return func(ctx context.Context, env *router.Env) error {
		if !env.IsOwner {
			return sendText(ctx, env.Cli, env.Chat, "owner only")
		}
		if len(env.Args) < 1 {
			return sendText(ctx, env.Cli, env.Chat, "usage: supply a signal id")
		}
		if err := fn(ctx, env.Args[0]); err != nil {
			return sendText(ctx, env.Cli, env.Chat, "signals: "+err.Error())
		}
		return sendText(ctx, env.Cli, env.Chat, "#"+env.Args[0]+" "+verb)
	}
}

// --- alerter (MQTT subscriber) --------------------------------------------

// StartSignalAlerter subscribes to signalhunter/hot on the Mosquitto broker
// (reusing the same broker as the intercom bridge) and DMs the first owner.
// No-op unless SIGNAL_ALERTS=on, matching the presence-alerter pattern.
func StartSignalAlerter(ctx context.Context, cli *whatsmeow.Client, cfg *config.Config, log zerolog.Logger) {
	if strings.ToLower(os.Getenv("SIGNAL_ALERTS")) != "on" {
		log.Info().Msg("signal alerts disabled (SIGNAL_ALERTS!=on)")
		return
	}
	if len(cfg.Owners) == 0 {
		log.Warn().Msg("signal alerts: no OWNERS configured; skipping")
		return
	}
	broker := firstNonEmpty(os.Getenv("SIGNALS_MQTT_BROKER"), "tcp://127.0.0.1:1883")
	topicHot := firstNonEmpty(os.Getenv("SIGNALS_MQTT_TOPIC_HOT"), "signalhunter/hot")
	topicDig := firstNonEmpty(os.Getenv("SIGNALS_MQTT_TOPIC_DIGEST"), "signalhunter/digest")

	opts := mqtt.NewClientOptions().
		AddBroker(broker).
		SetClientID(firstNonEmpty(os.Getenv("SIGNALS_MQTT_CLIENT_ID"), "wabot-signals")).
		SetUsername(os.Getenv("SIGNALS_MQTT_USER")).
		SetPassword(os.Getenv("SIGNALS_MQTT_PASS")).
		SetAutoReconnect(true).
		SetMaxReconnectInterval(2 * time.Minute).
		SetConnectTimeout(10 * time.Second).
		SetKeepAlive(60 * time.Second).
		SetCleanSession(true)

	ownerJID := types.JID{User: cfg.Owners[0], Server: types.DefaultUserServer}

	hotHandler := func(_ mqtt.Client, m mqtt.Message) {
		var ev struct {
			ID       int64    `json:"id"`
			Title    string   `json:"title"`
			URL      string   `json:"url"`
			Source   string   `json:"source"`
			Category string   `json:"category"`
			Score    float64  `json:"score"`
			Matched  []string `json:"matched,omitempty"`
		}
		if err := json.Unmarshal(m.Payload(), &ev); err != nil {
			log.Err(err).Msg("hot event decode")
			return
		}
		text := fmt.Sprintf("Hot signal #%d [%.1f %s]\n%s\n%s", ev.ID, ev.Score, catShort(ev.Category), ev.Title, ev.URL)
		if len(ev.Matched) > 0 {
			text += "\nmatches: " + strings.Join(ev.Matched, ", ")
		}
		text += "\n\n!signal " + fmt.Sprint(ev.ID) + " · !bookmark " + fmt.Sprint(ev.ID) + " · !opp " + fmt.Sprint(ev.ID)
		if err := sendText(ctx, cli, ownerJID, text); err != nil {
			log.Err(err).Msg("hot alert send")
		}
	}

	digestHandler := func(_ mqtt.Client, m mqtt.Message) {
		var ev struct {
			Total      int            `json:"total"`
			Window     string         `json:"window"`
			ByCategory map[string]int `json:"by_category"`
			Top        []struct {
				ID       int64   `json:"id"`
				Title    string  `json:"title"`
				URL      string  `json:"url"`
				Score    float64 `json:"score"`
				Category string  `json:"category"`
			} `json:"top"`
		}
		if err := json.Unmarshal(m.Payload(), &ev); err != nil {
			log.Err(err).Msg("digest decode")
			return
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Signal digest · %s · %d total\n", ev.Window, ev.Total)
		for k, v := range ev.ByCategory {
			if k == "" || k == "uncategorized" {
				continue
			}
			fmt.Fprintf(&b, "· %s: %d\n", catShort(k), v)
		}
		if len(ev.Top) > 0 {
			b.WriteString("\nTop:\n")
			for _, t := range ev.Top {
				fmt.Fprintf(&b, "#%d [%.1f %s] %s\n", t.ID, t.Score, catShort(t.Category), truncate(t.Title, 60))
			}
		}
		if err := sendText(ctx, cli, ownerJID, strings.TrimRight(b.String(), "\n")); err != nil {
			log.Err(err).Msg("digest alert send")
		}
	}

	opts.SetOnConnectHandler(func(c mqtt.Client) {
		log.Info().Str("broker", broker).Msg("signal alerter mqtt connected")
		if t := c.Subscribe(topicHot, 1, hotHandler); t.Wait() && t.Error() != nil {
			log.Err(t.Error()).Str("topic", topicHot).Msg("subscribe failed")
		}
		if t := c.Subscribe(topicDig, 1, digestHandler); t.Wait() && t.Error() != nil {
			log.Err(t.Error()).Str("topic", topicDig).Msg("subscribe failed")
		}
	})
	opts.SetConnectionLostHandler(func(_ mqtt.Client, err error) {
		log.Warn().Err(err).Msg("signal alerter mqtt disconnected")
	})

	client := mqtt.NewClient(opts)
	tok := client.Connect()
	if !tok.WaitTimeout(10 * time.Second) {
		log.Warn().Msg("signal alerter: mqtt connect timed out; auto-reconnect will keep trying")
	} else if err := tok.Error(); err != nil {
		log.Warn().Err(err).Msg("signal alerter: mqtt connect failed")
	}
	go func() {
		<-ctx.Done()
		client.Disconnect(500)
	}()
}

// --- helpers ---------------------------------------------------------------

func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	// Rune-safe truncate.
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func bookmarkFlag(b bool) string {
	if b {
		return " · bookmarked"
	}
	return ""
}

func catShort(c string) string {
	// Compress long category names for mobile display.
	switch c {
	case "shopify_ecosystem":
		return "shop"
	case "tech_change":
		return "tech"
	case "tech_limitation":
		return "limit"
	case "hidden_capability":
		return "hidden"
	case "automation_gap":
		return "gap"
	case "manual_workaround":
		return "wa"
	case "money_movement":
		return "$"
	case "customer_dissatisfaction":
		return "sad"
	case "switching_behavior":
		return "switch"
	case "emerging_behavior":
		return "emerg"
	case "technology_combination":
		return "combo"
	case "", "uncategorized":
		return "-"
	default:
		return c
	}
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
