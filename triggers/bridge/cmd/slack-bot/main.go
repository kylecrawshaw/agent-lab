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
// With userIDMode: identity (LAB_IDENTITY), for the access broker:
//
//	ACCESS_BROKER_URL       the broker's address (overrides identity.brokerURL)
//	BROKER_BOT_TOKEN        bearer the bot presents to the broker's /v1 API
//	SLACK_BOT_EVENTS_TOKEN  optional bearer the broker presents to /identity/events
//	KAGENT_SA_TOKEN_FILE    projected ServiceAccount token (audience
//	                        kagent-invocation) sent for runs with no Slack
//	                        requester, which the trigger bridge starts under
//	                        the same ServiceAccount
//
// See triggers/slack/README.md for creating the Slack app from its manifest.
package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/identity"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/slackbot"
)

type slackAPI struct {
	api  *slack.Client
	team string // the workspace, for streaming messages in channels
}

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

func (s slackAPI) EphemeralBlocks(ctx context.Context, channel, user, threadTS, text string, blocks []slack.Block) error {
	opts := []slack.MsgOption{slack.MsgOptionText(text, false), slack.MsgOptionBlocks(blocks...)}
	if threadTS != "" {
		opts = append(opts, slack.MsgOptionTS(threadTS))
	}
	_, err := s.api.PostEphemeralContext(ctx, channel, user, opts...)
	return err
}

// UserEmail reads the profile email (needs users:read and users:read.email).
func (s slackAPI) UserEmail(ctx context.Context, user string) (string, error) {
	u, err := s.api.GetUserInfoContext(ctx, user)
	if err != nil {
		return "", err
	}
	if u.Profile.Email == "" {
		return "", fmt.Errorf("no email on the Slack profile of %s", user)
	}
	return u.Profile.Email, nil
}

// ReplaceEphemeral replaces an only-you message through the response_url of
// a click on it, which is the only way to change one.
func (s slackAPI) ReplaceEphemeral(ctx context.Context, responseURL, text string, blocks []slack.Block) error {
	if slackResponseURL(responseURL) == "" {
		return errors.New("not a Slack response URL")
	}
	return slack.PostWebhookContext(ctx, responseURL, &slack.WebhookMessage{
		Text: text, Blocks: &slack.Blocks{BlockSet: blocks}, ResponseType: slack.ResponseTypeEphemeral, ReplaceOriginal: true,
	})
}

// slackResponseURL keeps a click's response_url only when it is Slack's own
// (https://hooks.slack.com/...), so nothing else is ever posted to.
func slackResponseURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "hooks.slack.com" {
		return ""
	}
	return raw
}

func (s slackAPI) UpdateMessage(ctx context.Context, channel, ts, text string, blocks []slack.Block) error {
	_, _, _, err := s.api.UpdateMessageContext(ctx, channel, ts, slack.MsgOptionText(text, false), slack.MsgOptionBlocks(blocks...))
	return err
}

func (s slackAPI) ReplyTurn(ctx context.Context, channel, threadTS, text, as string, turn slackbot.Turn) error {
	opts := []slack.MsgOption{slack.MsgOptionText(text, false), slack.MsgOptionTS(threadTS),
		slack.MsgOptionMetadata(slack.SlackMetadata{EventType: slackbot.TurnEventType, EventPayload: turnPayload(turn)})}
	if as != "" {
		opts = append(opts, slack.MsgOptionUsername(as))
	}
	_, _, err := s.api.PostMessageContext(ctx, channel, opts...)
	return err
}

// turnPayload is a Turn as Slack message metadata. "user" is written only
// when set (identity mode), so tags in the other modes stay as they were.
func turnPayload(turn slackbot.Turn) map[string]any {
	p := map[string]any{"agent": turn.Agent, "context_id": turn.ContextID}
	if turn.User != "" {
		p["user"] = turn.User
	}
	return p
}

// threadReplies reads a whole thread, oldest first, with message metadata.
func (s slackAPI) threadReplies(ctx context.Context, channel, threadTS string) ([]slack.Message, error) {
	var out []slack.Message
	cursor := ""
	for page := 0; page < 10; page++ {
		msgs, more, next, err := s.api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{
			ChannelID: channel, Timestamp: threadTS, Cursor: cursor, Limit: 200, IncludeAllMetadata: true,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, msgs...)
		if !more || next == "" {
			break
		}
		cursor = next
	}
	return out, nil
}

// ThreadTurn reads the thread for the bot's last Turn tag for user (anyone's
// when user is empty), and whether the thread has any tag at all.
func (s slackAPI) ThreadTurn(ctx context.Context, channel, threadTS, user string) (slackbot.Turn, bool, bool, error) {
	msgs, err := s.threadReplies(ctx, channel, threadTS)
	if err != nil {
		return slackbot.Turn{}, false, false, err
	}
	turn, ok, tagged := newestTurn(msgs, user)
	return turn, ok, tagged, nil
}

// newestTurn picks the last Turn tag for user out of a thread read oldest first.
func newestTurn(msgs []slack.Message, user string) (slackbot.Turn, bool, bool) {
	var newest *slackbot.Turn
	tagged := false
	for _, m := range msgs { // oldest first: keep the last tag seen
		if m.Metadata.EventType != slackbot.TurnEventType {
			continue
		}
		agent, _ := m.Metadata.EventPayload["agent"].(string)
		ctxID, _ := m.Metadata.EventPayload["context_id"].(string)
		owner, _ := m.Metadata.EventPayload["user"].(string)
		if agent != "" {
			tagged = true
		}
		if agent != "" && ctxID != "" && (user == "" || owner == user) {
			newest = &slackbot.Turn{Agent: agent, ContextID: ctxID, User: owner}
		}
	}
	if newest == nil {
		return slackbot.Turn{}, false, tagged
	}
	return *newest, true, tagged
}

// ThreadText reads the last 30 messages of a thread, oldest first, for the
// context a newcomer's Session starts with.
func (s slackAPI) ThreadText(ctx context.Context, channel, threadTS string) ([]slackbot.ThreadMessage, error) {
	msgs, err := s.threadReplies(ctx, channel, threadTS)
	if err != nil {
		return nil, err
	}
	return threadMessages(msgs), nil
}

func threadMessages(msgs []slack.Message) []slackbot.ThreadMessage {
	if len(msgs) > 30 {
		msgs = msgs[len(msgs)-30:]
	}
	out := make([]slackbot.ThreadMessage, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, slackbot.ThreadMessage{
			TS: m.Timestamp, User: m.User, Text: m.Text,
			Bot:    m.BotID != "" || m.SubType == "bot_message",
			Name:   m.Username,
			Blocks: len(m.Blocks.BlockSet) > 0,
			Tagged: m.Metadata.EventType == slackbot.TurnEventType,
		})
	}
	return out
}

func (s slackAPI) StartStream(ctx context.Context, channel, threadTS, recipient string, chunks []slack.StreamChunk) (string, error) {
	opts := []slack.MsgOption{slack.MsgOptionTS(threadTS), slack.MsgOptionChunks(chunks...)}
	// Outside a DM Slack needs to know who the stream is for.
	if !strings.HasPrefix(channel, "D") && recipient != "" {
		opts = append(opts, slack.MsgOptionRecipientUserID(recipient), slack.MsgOptionRecipientTeamID(s.team))
	}
	_, ts, err := s.api.StartStreamContext(ctx, channel, opts...)
	return ts, err
}

func (s slackAPI) AppendStream(ctx context.Context, channel, ts string, chunks []slack.StreamChunk) error {
	_, _, err := s.api.AppendStreamContext(ctx, channel, ts, slack.MsgOptionChunks(chunks...))
	return err
}

func (s slackAPI) StopStream(ctx context.Context, channel, ts string, chunks []slack.StreamChunk) error {
	var opts []slack.MsgOption
	if len(chunks) > 0 {
		opts = append(opts, slack.MsgOptionChunks(chunks...))
	}
	_, _, err := s.api.StopStreamContext(ctx, channel, ts, opts...)
	return err
}

func (s slackAPI) DeleteMessage(ctx context.Context, channel, ts string) error {
	_, _, err := s.api.DeleteMessageContext(ctx, channel, ts)
	return err
}

func (s slackAPI) PostTurn(ctx context.Context, channel, text string, turn slackbot.Turn) (string, error) {
	_, ts, err := s.api.PostMessageContext(ctx, channel, slack.MsgOptionText(text, false),
		slack.MsgOptionMetadata(slack.SlackMetadata{EventType: slackbot.TurnEventType, EventPayload: turnPayload(turn)}))
	return ts, err
}

func (s slackAPI) UploadFile(ctx context.Context, channel, threadTS, name string, data []byte) error {
	_, err := s.api.UploadFileContext(ctx, slack.UploadFileParameters{
		Reader: bytes.NewReader(data), FileSize: len(data), Filename: name, Title: name,
		Channel: channel, ThreadTimestamp: threadTS,
	})
	return err
}

// Download reads a file shared in Slack with the bot token, refusing one
// larger than limit.
func (s slackAPI) Download(ctx context.Context, url string, limit int) ([]byte, error) {
	if !strings.HasPrefix(url, "https://files.slack.com/") {
		return nil, fmt.Errorf("not a Slack file URL")
	}
	var buf limitedBuffer
	buf.limit = limit
	if err := s.api.GetFileContext(ctx, url, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// limitedBuffer fails a write past its limit.
type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.limit {
		return 0, fmt.Errorf("file is over %d bytes", b.limit)
	}
	return b.Buffer.Write(p)
}

func (s slackAPI) GroupMembers(ctx context.Context, group string) ([]string, error) {
	return s.api.GetUserGroupMembersContext(ctx, group)
}

func (s slackAPI) OpenView(ctx context.Context, triggerID string, view slack.ModalViewRequest) error {
	_, err := s.api.OpenViewContext(ctx, triggerID, view)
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
	var overlays []string
	flag.Func("config-overlay", "optional file laid over --config, key by key; repeat it to lay several in order (the identity overlay sets userIDMode with it, the locked one identity.tokenOnly)", func(v string) error {
		if v != "" {
			overlays = append(overlays, v)
		}
		return nil
	})
	health := flag.String("health", ":8080", "health endpoint address")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel(os.Getenv("LOG_LEVEL"))}))

	cfg, err := slackbot.LoadConfig(*configPath, overlays...)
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
	// Unary calls get a timeout; streams follow the run for as long as it
	// lasts, and pick it up again if the connection drops.
	client := &a2a.Client{GatewayURL: cfg.GatewayURL, HTTP: &http.Client{Timeout: 15 * time.Minute}, StreamHTTP: &http.Client{}}
	var people slackbot.Identity
	// In identity mode every A2A request asks the access broker for the
	// person's token; runs with no Slack requester keep the shared user.
	if cfg.UserIDMode == "identity" {
		cfg.Identity.Team = auth.TeamID
		if u := strings.TrimSpace(os.Getenv("ACCESS_BROKER_URL")); u != "" {
			cfg.Identity.BrokerURL = strings.TrimRight(u, "/")
		}
		botBearer := strings.TrimSpace(os.Getenv("BROKER_BOT_TOKEN"))
		if botBearer == "" {
			log.Error("userIDMode identity needs BROKER_BOT_TOKEN")
			os.Exit(1)
		}
		broker := &identity.Client{BaseURL: cfg.Identity.BrokerURL, BotToken: botBearer, HTTP: &http.Client{Timeout: 10 * time.Second}}
		// Runs the trigger bridge started belong to its ServiceAccount; the
		// bot runs as the same account and follows them with its token.
		var service func(context.Context, string) (a2a.Credentials, error)
		if f := strings.TrimSpace(os.Getenv("KAGENT_SA_TOKEN_FILE")); f != "" {
			service = a2a.FileBearer(f)
			log.Info("runs with no Slack requester use the ServiceAccount token", "file", f)
		}
		client.Credentials = brokerCredentials(broker, auth.TeamID, cfg.UserID, cfg.Identity.GatewayURL, service)
		// Locked mode: kagent knows a person only from their token.
		client.TokenOnly = cfg.Identity.TokenOnly
		if cfg.Identity.GatewayURL != "" {
			log.Info("people's calls go through the proxy", "gateway", cfg.Identity.GatewayURL)
		}
		people = brokerIdentity{broker: broker, team: auth.TeamID}
		log.Info("identity mode: people sign in through the access broker", "broker", cfg.Identity.BrokerURL)
	} else if os.Getenv("KAGENT_SA_TOKEN_FILE") != "" {
		log.Warn("KAGENT_SA_TOKEN_FILE is used only with userIDMode identity; ignoring it", "mode", cfg.UserIDMode)
	}
	h := &slackbot.Handler{
		Config:    cfg,
		Slack:     slackAPI{api: api, team: auth.TeamID},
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
		Answer: func(ctx context.Context, userID string, req a2a.Answer) (*a2a.Result, error) {
			c := *client
			c.UserID = userID
			ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
			defer cancel()
			return c.Answer(ctx, req)
		},
		Stream: func(ctx context.Context, userID string, req a2a.Request, obs a2a.Observer) (*a2a.Result, error) {
			c := *client
			c.UserID = userID
			return c.Stream(ctx, req, obs)
		},
		RespondStream: func(ctx context.Context, userID string, req a2a.Response, obs a2a.Observer) (*a2a.Result, error) {
			c := *client
			c.UserID = userID
			return c.RespondStream(ctx, req, obs)
		},
		AnswerStream: func(ctx context.Context, userID string, req a2a.Answer, obs a2a.Observer) (*a2a.Result, error) {
			c := *client
			c.UserID = userID
			return c.AnswerStream(ctx, req, obs)
		},
		Cancel: func(ctx context.Context, userID, namespace, agent, taskID string) (*a2a.Result, error) {
			c := *client
			c.UserID = userID
			ctx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			return c.Cancel(ctx, namespace, agent, taskID)
		},
		Follow: func(ctx context.Context, userID, namespace, agent, taskID string) (*a2a.Result, error) {
			c := *client
			c.UserID = userID
			ctx, cancel := context.WithTimeout(ctx, 24*time.Hour)
			defer cancel()
			return c.Follow(ctx, namespace, agent, taskID)
		},
		Task: func(ctx context.Context, userID, namespace, agent, taskID string) (*a2a.Result, error) {
			c := *client
			c.UserID = userID
			ctx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			return c.Task(ctx, namespace, agent, taskID)
		},
		Identity: people,
	}

	// Pending approvals survive a restart when STATE_DIR is a volume.
	if dir := strings.TrimSpace(os.Getenv("STATE_DIR")); dir != "" {
		store, err := slackbot.OpenWaitStore(dir)
		if err != nil {
			log.Error("open state dir", "dir", dir, "error", err)
			os.Exit(1)
		}
		h.Waits = store
		h.RestoreWaits(ctx)
		// Messages from people who are not signed in yet wait here.
		held, err := slackbot.OpenHeldStore(dir)
		if err != nil {
			log.Error("open state dir", "dir", dir, "error", err)
			os.Exit(1)
		}
		h.Held = held
	}

	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		// The trigger bridge hands over runs it started, so their approvals
		// and questions reach Slack (see PresentUnowned).
		mux.HandleFunc("POST /watch", watchHandler(h, strings.TrimSpace(os.Getenv("SLACK_BOT_WATCH_TOKEN"))))
		// The access broker says when someone has signed in (identity mode).
		mux.HandleFunc("POST /identity/events", identityEventsHandler(h, strings.TrimSpace(os.Getenv("SLACK_BOT_EVENTS_TOKEN"))))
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
					if pick, ok := toPick(cb); ok {
						go h.StartWith(ctx, pick.channel, pick.user, pick.agent)
						continue
					}
					if a, ok := toAction(cb); ok {
						go h.HandleAction(ctx, a)
					}
				}
			case socketmode.EventTypeSlashCommand:
				cmd, ok := evt.Data.(slack.SlashCommand)
				if evt.Request == nil {
					continue
				}
				if !ok || cmd.Command != "/agents" {
					_ = sm.Ack(*evt.Request)
					continue
				}
				// The reply is ephemeral, sent as the ack: the agent menu, or
				// for a subcommand the person's sign-in and connections. Those
				// ask the broker, so they run off the event loop, within the
				// 3 seconds Slack waits for an ack.
				req := *evt.Request
				go func() {
					ctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
					defer cancel()
					_ = sm.Ack(req, map[string]any{"response_type": "ephemeral", "blocks": agentsCommand(ctx, h, cfg.UserIDMode == "identity", cmd.UserID, cmd.Text)})
				}()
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
				// Slack's own stop control on an agent thread.
				if stop, ok := toStop(outer.InnerEvent.Data); ok {
					go h.Stop(ctx, stop.Channel, stop.ThreadTimestamp, stop.User)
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

// tokenSource is the part of the broker client the credentials hook uses.
type tokenSource interface {
	Token(ctx context.Context, team, user string) (identity.Token, error)
}

// brokerCredentials is the a2a client's credentials hook in identity mode.
// The subject is a bare Slack user ID (see Handler.userID); it becomes the
// person's email and bearer token. The empty subject, a run with no Slack
// requester, is sent with service (the ServiceAccount token the trigger
// bridge also uses) when there is one. The shared user, and the empty
// subject without service, is sent as X-User-Id with no bearer, as before. A
// person who is not signed in comes back as a2a.ErrNoCredentials wrapping
// identity.ErrNotSignedIn. A person's credentials name gateway, when set
// (oauth2-proxy), as where their calls go; the ServiceAccount's and the
// shared user's keep the client's gateway, the controller, because the
// proxy refuses anything but a Keycloak token.
func brokerCredentials(broker tokenSource, team, shared, gateway string, service func(context.Context, string) (a2a.Credentials, error)) func(context.Context, string) (a2a.Credentials, error) {
	return func(ctx context.Context, subject string) (a2a.Credentials, error) {
		if subject == "" && service != nil {
			return service(ctx, subject)
		}
		if subject == "" || subject == shared {
			return a2a.Credentials{UserID: shared}, nil
		}
		tok, err := broker.Token(ctx, team, subject)
		if err != nil {
			if _, ok := identity.IsNotSignedIn(err); ok {
				return a2a.Credentials{}, fmt.Errorf("%w: %w", a2a.ErrNoCredentials, err)
			}
			return a2a.Credentials{}, err
		}
		if tok.Email == "" || tok.Access == "" {
			return a2a.Credentials{}, errors.New("access broker: token without an email")
		}
		return a2a.Credentials{UserID: tok.Email, Bearer: tok.Access, GatewayURL: gateway}, nil
	}
}

type pick struct{ channel, user, agent string }

// toPick reads a choice from the /agents menu.
func toPick(cb slack.InteractionCallback) (pick, bool) {
	if cb.Type != slack.InteractionTypeBlockActions {
		return pick{}, false
	}
	for _, a := range cb.ActionCallback.BlockActions {
		if a.ActionID != slackbot.ActionPickAgent || a.SelectedOption.Value == "" {
			continue
		}
		channel := cb.Channel.ID
		if channel == "" {
			channel = cb.Container.ChannelID
		}
		return pick{channel: channel, user: cb.User.ID, agent: a.SelectedOption.Value}, channel != ""
	}
	return pick{}, false
}

// watchHandler accepts {"agent": "namespace/name", "taskId": "..."} from the
// trigger bridge. With a token set, the caller must send it as a bearer token.
func watchHandler(h *slackbot.Handler, token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			Agent  string `json:"agent"`
			TaskID string `json:"taskId"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := h.WatchUnowned(r.Context(), req.Agent, req.TaskID); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}
}

// identityEvents is the part of the handler /identity/events drives.
type identityEvents interface {
	IdentityEvent(ctx context.Context, ev slackbot.IdentityEvent)
}

// identityEventsHandler accepts an event from the access broker, such as
// {"type":"signed_in","slackTeam":"T..","slackUser":"U..","ref":".."}, and
// handles it in the background. With a token set, the caller must send it as
// a bearer token. Events are hints the handler checks with the broker, so
// the token is optional, as for /watch.
func identityEventsHandler(h identityEvents, token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var ev slackbot.IdentityEvent
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&ev); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if ev.Type == "" || ev.SlackUser == "" {
			http.Error(w, "type and slackUser are required", http.StatusBadRequest)
			return
		}
		go h.IdentityEvent(context.WithoutCancel(r.Context()), ev)
		w.WriteHeader(http.StatusAccepted)
	}
}

// The broker client offers the vendor API too (step 3), and the Slack
// client can replace an only-you message after a click on it.
var (
	_ slackbot.Vendors           = brokerIdentity{}
	_ slackbot.EphemeralReplacer = slackAPI{}
)

// brokerIdentity is the access broker for one Slack workspace.
type brokerIdentity struct {
	broker *identity.Client
	team   string
}

func (b brokerIdentity) Token(ctx context.Context, slackUser string) (identity.Token, error) {
	return b.broker.Token(ctx, b.team, slackUser)
}

func (b brokerIdentity) SignInLink(ctx context.Context, slackUser, email, ref string) (string, error) {
	l, err := b.broker.SignInLink(ctx, identity.LinkRequest{Team: b.team, User: slackUser, Email: email, Ref: ref})
	return l.URL, err
}

func (b brokerIdentity) ClaimMissing(ctx context.Context, slackUser string, since time.Time) ([]string, error) {
	return b.broker.ClaimMissing(ctx, b.team, slackUser, since)
}

func (b brokerIdentity) ConnectLink(ctx context.Context, slackUser, vendor, ref string) (string, error) {
	l, err := b.broker.ConnectLink(ctx, b.team, slackUser, vendor, ref)
	return l.URL, err
}

func (b brokerIdentity) Connections(ctx context.Context, slackUser string) (identity.Connections, error) {
	return b.broker.Connections(ctx, b.team, slackUser)
}

func (b brokerIdentity) Disconnect(ctx context.Context, slackUser, vendor string) error {
	return b.broker.Disconnect(ctx, b.team, slackUser, vendor)
}

func (b brokerIdentity) SignOut(ctx context.Context, slackUser string) error {
	return b.broker.SignOut(ctx, b.team, slackUser)
}

// agentsHandler is the part of the handler /agents drives.
type agentsHandler interface {
	AgentMenu() []slack.Block
	Connections(ctx context.Context, user string) []slack.Block
	ConnectCommand(ctx context.Context, user, vendor string) []slack.Block
	SignOutCommand(ctx context.Context, user string) []slack.Block
}

// agentsUsage is the answer to an /agents subcommand the bot does not know.
const agentsUsage = "Usage: `/agents` to pick an agent, `/agents connections` to see your sign-in and connected accounts, " +
	"`/agents connect linear` to connect an account, `/agents signout` to sign out."

// agentsCommand is the reply to /agents with text: no text keeps the agent
// menu; in identity mode connections, connect <vendor> and signout manage the
// person's sign-in and vendor accounts. Outside identity mode any text gets
// the agent menu, as before those subcommands existed.
func agentsCommand(ctx context.Context, h agentsHandler, identityMode bool, user, text string) []slack.Block {
	f := strings.Fields(strings.ToLower(text))
	switch {
	case len(f) == 0 || !identityMode:
		return h.AgentMenu()
	case len(f) == 1 && f[0] == "connections":
		return h.Connections(ctx, user)
	case len(f) == 2 && f[0] == "connect":
		return h.ConnectCommand(ctx, user, f[1])
	case len(f) == 1 && (f[0] == "signout" || f[0] == "sign-out"):
		return h.SignOutCommand(ctx, user)
	}
	return []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, agentsUsage, false, false), nil, nil)}
}

// toStop reads Slack's agent_session_stopped event.
func toStop(data any) (slackevents.AgentSessionStoppedEvent, bool) {
	switch ev := data.(type) {
	case *slackevents.AgentSessionStoppedEvent:
		return *ev, ev.Channel != "" && ev.ThreadTimestamp != ""
	case slackevents.AgentSessionStoppedEvent:
		return ev, ev.Channel != "" && ev.ThreadTimestamp != ""
	}
	return slackevents.AgentSessionStoppedEvent{}, false
}

// stateValues flattens the input blocks' state to block ID -> values: typed
// text, or the values of the chosen options.
func stateValues(st *slack.BlockActionStates) map[string][]string {
	if st == nil {
		return nil
	}
	out := map[string][]string{}
	for blockID, byAction := range st.Values {
		for _, v := range byAction {
			switch {
			case len(v.SelectedOptions) > 0:
				for _, o := range v.SelectedOptions {
					out[blockID] = append(out[blockID], o.Value)
				}
			case v.SelectedOption.Value != "":
				out[blockID] = append(out[blockID], v.SelectedOption.Value)
			case v.Value != "":
				out[blockID] = append(out[blockID], v.Value)
			}
		}
	}
	return out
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
			ThreadTS: ev.ThreadTimeStamp, Mention: true, Files: inFiles(ev.Files)}, true
	case *slackevents.MessageEvent:
		// Skip edits, deletes, joins and anything a bot (including this one)
		// posted. A message with files has the file_share subtype.
		if ev.BotID != "" || (ev.SubType != "" && ev.SubType != "file_share") || ev.User == "" || ev.User == botUserID {
			return slackbot.Inbound{}, false
		}
		in := slackbot.Inbound{Channel: ev.Channel, ChannelType: ev.ChannelType, User: ev.User, Text: ev.Text,
			TS: ev.TimeStamp, ThreadTS: ev.ThreadTimeStamp}
		if ev.Message != nil {
			in.Files = inFiles(ev.Message.Files)
		}
		return in, true
	}
	return slackbot.Inbound{}, false
}

// buttons are the action IDs the handler acts on; other interactions (a
// radio button picked before Submit, say) need nothing.
var buttons = map[string]bool{slackbot.ActionApprove: true, slackbot.ActionReject: true, slackbot.ActionAnswer: true,
	slackbot.ActionStop: true, slackbot.ActionRetry: true, slackbot.ActionDecideEach: true, slackbot.ActionShowArgs: true,
	slackbot.ActionRerun: true, slackbot.ActionDisconnect: true, slackbot.ActionSignOut: true}

func inFiles(files []slack.File) []slackbot.InFile {
	var out []slackbot.InFile
	for _, f := range files {
		if f.URLPrivateDownload == "" {
			continue
		}
		out = append(out, slackbot.InFile{Name: f.Name, MediaType: f.Mimetype, URL: f.URLPrivateDownload, Size: f.Size})
	}
	return out
}

// toAction picks a known button out of a block_actions payload.
func toAction(cb slack.InteractionCallback) (slackbot.Action, bool) {
	if cb.Type != slack.InteractionTypeBlockActions {
		return slackbot.Action{}, false
	}
	for _, a := range cb.ActionCallback.BlockActions {
		if !buttons[a.ActionID] {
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
		return slackbot.Action{Channel: channel, MessageTS: ts, ThreadTS: thread, User: cb.User.ID, ActionID: a.ActionID, Value: a.Value,
			Values: stateValues(cb.BlockActionState), TriggerID: cb.TriggerID, ResponseURL: slackResponseURL(cb.ResponseURL)}, true
	}
	return slackbot.Action{}, false
}
