// wabot — a lightweight native WhatsApp bot built on whatsmeow.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/sirajju/whatsapp-bot-with-ai/internal/ai"
	"github.com/sirajju/whatsapp-bot-with-ai/internal/aitools"
	"github.com/sirajju/whatsapp-bot-with-ai/internal/auth"
	"github.com/sirajju/whatsapp-bot-with-ai/internal/commands"
	"github.com/sirajju/whatsapp-bot-with-ai/internal/config"
	"github.com/sirajju/whatsapp-bot-with-ai/internal/household"
	"github.com/sirajju/whatsapp-bot-with-ai/internal/intercom"
	"github.com/sirajju/whatsapp-bot-with-ai/internal/monitor"
	"github.com/sirajju/whatsapp-bot-with-ai/internal/router"
	"github.com/sirajju/whatsapp-bot-with-ai/internal/store"
)

func main() {
	commands.SetOSExit(os.Exit)

	cfg, err := config.Load()
	if err != nil {
		panicLog("config", err)
	}
	lvl, _ := zerolog.ParseLevel(cfg.LogLevel)
	if lvl == zerolog.NoLevel {
		lvl = zerolog.InfoLevel
	}
	log := zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: time.RFC3339}).
		Level(lvl).With().Timestamp().Logger()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// State store (sqlite) lives alongside the session DB.
	st, err := store.Open(filepath.Join(cfg.SessionDir, "state"))
	if err != nil {
		log.Fatal().Err(err).Msg("open store")
	}
	defer st.Close()

	cli, err := auth.NewClient(ctx, cfg.SessionDir, log)
	if err != nil {
		log.Fatal().Err(err).Msg("new client")
	}

	// Build router + register commands.
	r := router.New(cli, cfg, st, log)
	provider := ai.Pick(ai.Config{
		Preferred:       cfg.AIPreferred,
		OllamaURL:       cfg.OllamaURL, OllamaModel: cfg.OllamaModel,
		GroqKey:         cfg.GroqKey, GroqModel: cfg.GroqModel,
		AnthropicKey:    cfg.AnthropicKey, AnthropicMdl: cfg.AnthropicMdl,
		OpenAIKey:       cfg.OpenAIKey, OpenAIModel: cfg.OpenAIModel,
		GeminiKey:       cfg.GeminiKey, GeminiModel: cfg.GeminiModel,
		NvidiaKey:       cfg.NvidiaKey, NvidiaModel: cfg.NvidiaModel,
		OpenRouterKey:   cfg.OpenRouterKey, OpenRouterModel: cfg.OpenRouterModel,
		OpencodeArgv:    cfg.OpencodeArgv,
	})
	if provider != nil {
		log.Info().Str("provider", provider.Name()).Msg("AI provider ready")
	} else {
		log.Info().Msg("no AI provider configured")
	}

	// AI tool registry
	reg := aitools.NewRegistry()
	reg.RegisterAll()
	if _, canTool := provider.(ai.TooledProvider); canTool {
		log.Info().Int("tools", len(reg.Specs())).Msg("AI function-calling enabled")
	}

	// Intercom: WhatsApp voice note from owner → MQTT → wall-phone speaker.
	// Started before hooks so its Handle method is wired into the first hook
	// below and its HTTP server is up before messages start flowing.
	intercomBr, err := intercom.New(intercom.Config{
		Enabled:      cfg.IntercomEnabled,
		MQTTBroker:   cfg.IntercomMQTTBroker,
		MQTTUser:     cfg.IntercomMQTTUser,
		MQTTPassword: cfg.IntercomMQTTPassword,
		MQTTTopic:    cfg.IntercomMQTTTopic,
		HTTPListen:   cfg.IntercomHTTPListen,
		PublicURL:    cfg.IntercomPublicURL,
		CacheDir:     cfg.IntercomCacheDir,
		TLSCertFile:  cfg.IntercomTLSCert,
		TLSKeyFile:   cfg.IntercomTLSKey,
		Owners:       cfg.Owners,
	}, log)
	if err != nil {
		// Don't fatal — the rest of the bot works without intercom.
		log.Error().Err(err).Msg("intercom disabled due to startup error")
		intercomBr = nil
	}
	if intercomBr != nil {
		// Give the bridge the whatsmeow client so /voice-from-home can send
		// WhatsApp voice notes from the wall-phone kiosk.
		intercomBr.SetClient(cli)
	}
	defer func() {
		if intercomBr != nil {
			intercomBr.Stop()
		}
	}()

	// Passive hooks run before command dispatch, in order.
	// Intercom runs FIRST so a voice note from an owner is captured before
	// anything else (AI fallback, TTS, etc.) has a chance to touch it.
	if intercomBr != nil {
		r.AddHook(func(ctx context.Context, env *router.Env) bool {
			return intercomBr.Handle(ctx, env.Cli, env.Msg)
		})
	}
	// Welcome fires next so a brand-new DM gets greeted AND auto-enabled for AI
	// before any other hook or handler sees the message.
	r.AddHook(commands.WelcomeHook())
	r.AddHook(commands.BlocklistHook())
	r.AddHook(commands.AntilinkHook())
	// Fallback: in AI session mode, bare messages go to the LLM.
	r.SetFallback(commands.AIFallback(provider, reg))

	start := time.Now()
	// Core
	r.Register("ping", "liveness check", commands.Ping(start))
	// AI
	r.Register("ai", "ask the LLM (no args = enter chat mode)", commands.AI(provider, reg), "chat", "gpt")
	r.Register("endai", "leave AI chat mode", commands.EndAI())
	r.Register("clearai", "wipe AI chat memory for this chat", commands.ClearAI())
	r.Register("persona", "switch AI persona for this chat", commands.SetPersona())
	r.Register("run", "owner: run a script from ./scripts/", commands.Run())
	// Personal productivity
	r.Register("remind", "set a reminder (e.g. 1h30m or 2d)", commands.Remind())
	r.Register("reminders", "list pending reminders", commands.Reminders())
	r.Register("unremind", "cancel a reminder by id", commands.Unremind())
	r.Register("todo", "todo add/list/done/del", commands.Todo())
	r.Register("skill", "run a skill from ./skills/", commands.Skill())
	r.Register("skills", "list available skills", commands.Skills())
	r.Register("expense", "shared expense tracker (see !expense help)", commands.Expense(), "exp")
	// System
	r.Register("status", "owner: RAM / disk / uptime snapshot", commands.Status(start), "sysinfo")
	r.Register("sh", "owner: run a bash command", commands.Sh())
	r.Register("whoami", "show how the bot identifies you", commands.Whoami())
	// Stickers
	r.Register("sticker", "reply to image/video → sticker", commands.Sticker(), "s")
	r.Register("toimg", "reply to a sticker → jpeg image", commands.Toimg())
	r.Register("stext", "render text as a sticker", commands.Stext())
	// Group moderation
	r.Register("kick", "owner: remove quoted/named user", commands.Kick())
	r.Register("add", "owner: add a user by phone", commands.Add())
	r.Register("promote", "owner: promote to admin", commands.Promote())
	r.Register("demote", "owner: demote admin", commands.Demote())
	r.Register("mute", "owner: lock group to admins-only", commands.Mute())
	r.Register("unmute", "owner: unlock group", commands.Unmute())
	r.Register("warn", "owner: warn user (auto-kick at 3)", commands.Warn())
	r.Register("warns", "show warn count", commands.Warns())
	r.Register("unwarn", "owner: clear warns", commands.Unwarn())
	r.Register("antilink", "owner: toggle link removal (on/off)", commands.Antilink())
	r.Register("welcome", "owner: set welcome message", commands.SetWelcome())
	r.Register("goodbye", "owner: set goodbye message", commands.SetGoodbye())
	// Downloader + fun
	r.Register("dl", "download video from URL (yt-dlp)", commands.Download(), "download")
	r.Register("tr", "translate text", commands.Translate(), "translate")
	r.Register("weather", "weather by city", commands.Weather())
	r.Register("8ball", "magic 8 ball", commands.EightBall())
	r.Register("roll", "roll dice (!roll 2d20)", commands.Roll())
	r.Register("calc", "arithmetic calculator", commands.Calc())
	r.Register("quote", "random inspirational quote", commands.Quote())
	r.Register("lyrics", "fetch song lyrics", commands.Lyrics())
	// Admin
	r.Register("broadcast", "owner: send to every joined group", commands.Broadcast())
	r.Register("send", "owner: !send <phone> <text> — DM someone from the bot", commands.Send())
	r.Register("block", "owner: block a user from the bot", commands.Block())
	r.Register("unblock", "owner: unblock a user", commands.Unblock())
	r.Register("restart", "owner: exit (expects supervisor to respawn)", commands.Restart())
	// Voice
	r.Register("tts", "text → voice note", commands.TTS())
	r.Register("ttsvoice", "pick Groq Orpheus voice for this chat", commands.TTSVoice())
	r.Register("voice", "speak text with a cloned voice", commands.Voice())
	r.Register("clonevoice", "owner: clone a voice from quoted voice note", commands.CloneVoice())
	r.Register("voices", "list cloned voices", commands.Voices())
	r.Register("stt", "reply to a voice note → transcribe (Groq Whisper)", commands.STT(), "transcribe")
	r.Register("sts", "reply to a voice note → re-voice as <name> (ElevenLabs)", commands.STS())
	// Extras
	r.Register("wiki", "Wikipedia summary", commands.Wiki())
	r.Register("define", "dictionary lookup", commands.Define(), "def")
	r.Register("urban", "Urban Dictionary", commands.Urban())
	r.Register("joke", "random joke", commands.Joke())
	r.Register("short", "shorten a URL (is.gd)", commands.Short())
	r.Register("qr", "generate a QR code image", commands.QR())
	r.Register("meme", "make a meme (memegen.link)", commands.Meme())
	// Presence (LAN tracker) — thin skill, HTTP-only; service is wifi-presence.
	r.Register("home", "owner: who is on the LAN right now", commands.Home(), "who")
	r.Register("devices", "owner: list every known LAN device", commands.DevicesList())
	r.Register("label", "owner: name a device by MAC — !label <mac> <name> [owner]", commands.LabelDevice())
	// Signals (startup discovery) — thin skill, HTTP-only; service is signalhunter.
	r.Register("signals", "owner: latest scored signals", commands.Signals(), "sig")
	r.Register("signal", "owner: show one signal — !signal <id>", commands.SignalDetail())
	r.Register("bookmark", "owner: bookmark a signal — !bookmark <id>", commands.SignalBookmark())
	r.Register("dismiss", "owner: dismiss a signal — !dismiss <id>", commands.SignalDismiss())
	r.Register("opp", "owner: promote signal to opportunity — !opp <id>", commands.SignalPromote())
	// CCTV — HTTP snapshot from IP Webcam on the wall phone, served back as image.
	// Passes intercomBr so wake/sleep commands can share the MQTT broker.
	r.Register("cctv", "owner: snapshot from the wall-phone camera", commands.CCTV(intercomBr), "cam", "snap")
	// Speedtest — measure latency, download, upload speeds via Cloudflare edge.
	r.Register("speedtest", "owner: test network download/upload speed", commands.Speedtest(), "speed")
	// Intruder — instant security audit (presence check + live room snapshot).
	r.Register("intruder", "owner: security audit (presence + camera snapshot)", commands.Intruder(intercomBr), "check", "security")
	// Gemini — trigger the official Gemini voice assistant/app on the wall phone.
	r.Register("gemini", "owner: trigger Gemini on wall phone (!gemini [live|app|off])", commands.WallphoneAssistant(intercomBr), "assistant")
	// Menu last so it sees everything else.
	r.Register("menu", "show this list", commands.Menu(r.Help()), "help")

	// Shared "send text to the first owner" func — used by the startup DM and
	// the system monitor. Returns false (silently) when no owners are set.
	notifyOwner := func(text string) bool {
		if len(cfg.Owners) == 0 {
			return false
		}
		owner := types.NewJID(cfg.Owners[0], types.DefaultUserServer)
		_, err := cli.SendMessage(ctx, owner, &waE2E.Message{Conversation: proto.String(text)})
		if err != nil {
			log.Warn().Err(err).Msg("notifyOwner: send failed")
			return false
		}
		return true
	}

	// Wire whatsmeow event handler.
	var startupNotified bool
	cli.AddEventHandler(func(evt any) {
		switch e := evt.(type) {
		case *events.Message:
			r.Dispatch(ctx, e)
		case *events.GroupInfo:
			commands.GroupParticipantHandler(cli, st)(e)
		case *events.Connected:
			log.Info().Msg("connected")
			if cfg.StartupNotify && !startupNotified {
				startupNotified = true
				go func() {
					// Give the WhatsApp session a beat to settle before sending.
					time.Sleep(3 * time.Second)
					host, _ := os.Hostname()
					notifyOwner(fmt.Sprintf("🟢 *wabot up* on `%s` at %s", host, time.Now().Format("Jan 2 15:04 MST")))
				}()
			}
		case *events.Disconnected:
			log.Warn().Msg("disconnected (whatsmeow will auto-reconnect)")
		case *events.LoggedOut:
			log.Error().Str("reason", e.Reason.String()).Msg("logged out — delete session/ and relink")
		}
	})

	switch strings.ToLower(cfg.LoginMode) {
	case "qr":
		if err := auth.LoginQR(ctx, cli, log); err != nil {
			log.Fatal().Err(err).Msg("qr login")
		}
	default:
		if err := auth.LoginPairing(ctx, cli, cfg.PairPhone, log); err != nil {
			log.Fatal().Err(err).Msg("pairing")
		}
	}

	// Kick off background jobs (reminders)
	commands.StartReminderLoop(ctx, cli, st, log)
	// Presence alerter forwards arrival/departure/new-device events from the
	// wifi-presence service to the first owner. No-op unless PRESENCE_ALERTS=on.
	commands.StartPresenceAlerter(ctx, cli, cfg, log)
	// Signal alerter subscribes to signalhunter/hot and signalhunter/digest on
	// the shared Mosquitto broker; forwards to the first owner. No-op unless
	// SIGNAL_ALERTS=on.
	commands.StartSignalAlerter(ctx, cli, cfg, log)
	// Household Pinger — subscribes to HOUSEHOLD_PING_TOPIC and DMs the first
	// owner on any message. Wakes the camera in background, grabs a snapshot, and
	// sends the photo with caption "Someone at home is calling you."
	if cfg.HouseholdEnabled && intercomBr != nil {
		sendPingPhoto := func(caption string) bool {
			if len(cfg.Owners) == 0 {
				return false
			}
			owner := types.NewJID(cfg.Owners[0], types.DefaultUserServer)
			snapCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			img, mime, err := commands.CaptureSnapshot(snapCtx, cfg, intercomBr)
			if err != nil {
				log.Warn().Err(err).Msg("household ping: capture snapshot failed")
				return false
			}
			if err := commands.SendImageWithCaption(snapCtx, cli, owner, img, mime, caption); err != nil {
				log.Warn().Err(err).Msg("household ping: send image failed")
				return false
			}
			return true
		}
		if _, err := household.NewPinger(intercomBr, cfg.HouseholdPingTopic, cfg.HouseholdPingCooldown, notifyOwner, sendPingPhoto, log); err != nil {
			log.Warn().Err(err).Msg("household ping not available")
		}
	}

	// System health monitor — probes cpu/ram/disk/temp on an interval and
	// DMs the first owner on threshold crossings.
	mon := monitor.New(monitor.Config{
		Enabled:  cfg.MonitorEnabled,
		Interval: cfg.MonitorInterval,
		MemPct:   cfg.MonitorMemPct,
		DiskPct:  cfg.MonitorDiskPct,
		LoadMult: cfg.MonitorLoadMult,
		TempC:    cfg.MonitorTempC,
		Cooldown: cfg.MonitorCooldown,
	}, log, func(text string) { notifyOwner(text) })
	go mon.Start(ctx)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Info().Msg("shutting down")
	cli.Disconnect()
}

func panicLog(where string, err error) {
	os.Stderr.WriteString(where + ": " + err.Error() + "\n")
	os.Exit(1)
}
