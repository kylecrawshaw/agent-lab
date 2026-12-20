// slack-bot connects a Slack workspace to kagent Agents over Socket Mode.
//
// Environment:
//
//	SLACK_BOT_TOKEN  xoxb-... bot token
//	SLACK_APP_TOKEN  xapp-... app-level token with connections:write
//
// Optional, for approvals of runs that have no Slack requester:
//
//	SLACK_APPROVAL_FALLBACK_CHANNEL  channel ID the approval is posted to
//	SLACK_APPROVAL_FALLBACK_OWNER    Slack user ID, the only one who may decide it
//
// See triggers/slack/README.md for creating the Slack app from its manifest.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/slackbot"
)

type slackAPI struct{ api *slack.Client }

func (s slackAPI) Reply(ctx context.Context, channel, threadTS, text, as string) error {
	opts := []slack.MsgOption{slack.MsgOptionText(text, false), slack.MsgOptionTS(threadTS)}
	if as != "" {
		opts = append(opts, slack.MsgOptionUsername(as))
	}
	_, _, err := s.api.PostMessageContext(ctx, channel, opts...)
	return err
}

func (s slackAPI) ReplyBlocks(ctx context.Context, channel, threadTS, text, as string, blocks []slack.Block) (string, error) {
	opts := []slack.MsgOption{slack.MsgOptionText(text, false), slack.MsgOptionBlocks(blocks...)}
	if threadTS != "" {
		opts = append(opts, slack.MsgOptionTS(threadTS))
	}
	if as != "" {
		opts = append(opts, slack.MsgOptionUsername(as))
	}
	_, ts, err := s.api.PostMessageContext(ctx, channel, opts...)
	return ts, err
}

func (s slackAPI) Ephemeral(ctx context.Context, channel, user, threadTS, text string) error {
	opts := []slack.MsgOption{slack.MsgOptionText(text, false)}
	if threadTS != "" {
		opts = append(opts, slack.MsgOptionTS(threadTS))
	}
	_, err := s.api.PostEphemeralContext(ctx, channel, user, opts...)
	return err
}

func (s slackAPI) UpdateMessage(ctx context.Context, channel, ts, text string, blocks []slack.Block) error {
	_, _, _, err := s.api.UpdateMessageContext(ctx, channel, ts, slack.MsgOptionText(text, false), slack.MsgOptionBlocks(blocks...))
	return err
}

func (s slackAPI) SetTitle(ctx context.Context, channel, threadTS, title string) error {
	return s.api.SetAssistantThreadsTitleContext(ctx, slack.AssistantThreadsSetTitleParameters{
		ChannelID: channel, ThreadTS: threadTS, Title: title,
	})
}

func (s slackAPI) SetStatus(ctx context.Context, channel, threadTS, status string, loading []string) error {
	return s.api.SetAssistantThreadsStatusContext(ctx, slack.AssistantThreadsSetStatusParameters{
		ChannelID: channel, ThreadTS: threadTS, Status: status, LoadingMessages: loading,
	})
}

func (s slackAPI) React(ctx context.Context, channel, ts, emoji string, add bool) error {
	ref := slack.NewRefToMessage(channel, ts)
	if add {
		return s.api.AddReactionContext(ctx, emoji, ref)
	}
	return s.api.RemoveReactionContext(ctx, emoji, ref)
}

func main() {
	configPath := flag.String("config", "/etc/slack-bot/slack.yaml", "slack-bot config")
	health := flag.String("health", ":8080", "health endpoint address")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel(os.Getenv("LOG_LEVEL"))}))

	cfg, err := slackbot.LoadConfig(*configPath)
	if err != nil {
		log.Error("load config", "error", err)
		os.Exit(1)
	}
	cfg.FallbackChannel = strings.TrimSpace(os.Getenv("SLACK_APPROVAL_FALLBACK_CHANNEL"))
	cfg.FallbackOwner = strings.TrimSpace(os.Getenv("SLACK_APPROVAL_FALLBACK_OWNER"))
	botToken, appToken := os.Getenv("SLACK_BOT_TOKEN"), os.Getenv("SLACK_APP_TOKEN")
	if botToken == "" || appToken == "" {
		log.Error("SLACK_BOT_TOKEN and SLACK_APP_TOKEN must be set")
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	api := slack.New(botToken, slack.OptionAppLevelToken(appToken))
	auth, err := api.AuthTestContext(ctx)
	if err != nil {
		log.Error("slack auth test", "error", err)
		os.Exit(1)
	}
	client := &a2a.Client{GatewayURL: cfg.GatewayURL, HTTP: &http.Client{Timeout: 15 * time.Minute}}
	h := &slackbot.Handler{
		Config:    cfg,
		Slack:     slackAPI{api: api},
		BotUserID: auth.UserID,
		Log:       log,
		Send: func(ctx context.Context, userID string, req a2a.Request) (*a2a.Result, error) {
			c := *client
			c.UserID = userID
			ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
			defer cancel()
			return c.Send(ctx, req)
		},
		Respond: func(ctx context.Context, userID string, req a2a.Response) (*a2a.Result, error) {
			c := *client
			c.UserID = userID
			ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
			defer cancel()
			return c.Respond(ctx, req)
		},
		Task: func(ctx context.Context, userID, namespace, agent, taskID string) (*a2a.Result, error) {
			c := *client
			c.UserID = userID
			ctx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			return c.Task(ctx, namespace, agent, taskID)
		},
	}

	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		srv := &http.Server{Addr: *health, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("health server", "error", err)
		}
	}()

	sm := socketmode.New(api)
	go func() {
		for evt := range sm.Events {
			switch evt.Type {
			case socketmode.EventTypeConnected:
				log.Info("connected to Slack", "bot", auth.User, "team", auth.Team)
			case socketmode.EventTypeConnectionError, socketmode.EventTypeInvalidAuth:
				log.Error("slack connection", "type", evt.Type, "data", evt.Data)
			case socketmode.EventTypeInteractive:
				if evt.Request != nil {
					_ = sm.Ack(*evt.Request)
				}
				if cb, ok := evt.Data.(slack.InteractionCallback); ok {
					if a, ok := toAction(cb); ok {
						go h.HandleAction(ctx, a)
					}
				}
			case socketmode.EventTypeEventsAPI:
				// Ack first: Slack retries anything not acknowledged within 3 seconds.
				if evt.Request != nil {
					_ = sm.Ack(*evt.Request)
				}
				outer, ok := evt.Data.(slackevents.EventsAPIEvent)
				if !ok {
					continue
				}
				if in, ok := toInbound(outer.InnerEvent.Data, auth.UserID); ok {
					go h.Handle(ctx, in)
				}
			}
		}
	}()
	log.Info("slack-bot starting", "gateway", cfg.GatewayURL, "default", cfg.DefaultAgent)
	if err := sm.RunContext(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("socket mode", "error", err)
		os.Exit(1)
	}
}

// logLevel reads LOG_LEVEL (debug, info, warn, error); anything else is info.
func logLevel(s string) slog.Level {
	var l slog.Level
	if err := l.UnmarshalText([]byte(strings.TrimSpace(s))); err != nil {
		return slog.LevelInfo
	}
	return l
}

func toInbound(data any, botUserID string) (slackbot.Inbound, bool) {
	switch ev := data.(type) {
	case *slackevents.AppMentionEvent:
		if ev.BotID != "" {
			return slackbot.Inbound{}, false
		}
		return slackbot.Inbound{Channel: ev.Channel, User: ev.User, Text: ev.Text, TS: ev.TimeStamp,
			ThreadTS: ev.ThreadTimeStamp, Mention: true}, true
	case *slackevents.MessageEvent:
		// Skip edits, deletes, joins and anything a bot (including this one) posted.
		if ev.BotID != "" || ev.SubType != "" || ev.User == "" || ev.User == botUserID {
			return slackbot.Inbound{}, false
		}
		return slackbot.Inbound{Channel: ev.Channel, ChannelType: ev.ChannelType, User: ev.User, Text: ev.Text,
			TS: ev.TimeStamp, ThreadTS: ev.ThreadTimeStamp}, true
	}
	return slackbot.Inbound{}, false
}

// toAction picks the approval button out of a block_actions payload.
func toAction(cb slack.InteractionCallback) (slackbot.Action, bool) {
	if cb.Type != slack.InteractionTypeBlockActions {
		return slackbot.Action{}, false
	}
	for _, a := range cb.ActionCallback.BlockActions {
		if a.ActionID != slackbot.ActionApprove && a.ActionID != slackbot.ActionReject {
			continue
		}
		ts, thread := cb.Container.MessageTs, cb.Container.ThreadTs
		if ts == "" {
			ts, thread = cb.Message.Timestamp, cb.Message.ThreadTimestamp
		}
		channel := cb.Channel.ID
		if channel == "" {
			channel = cb.Container.ChannelID
		}
		if ts == "" || channel == "" {
			return slackbot.Action{}, false
		}
		return slackbot.Action{Channel: channel, MessageTS: ts, ThreadTS: thread, User: cb.User.ID, ActionID: a.ActionID, Value: a.Value}, true
	}
	return slackbot.Action{}, false
}
