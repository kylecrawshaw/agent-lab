# Slack

`slack-bot` connects a Slack workspace to the agents over
[Socket Mode](https://api.slack.com/apis/socket-mode), so the bot works from a
laptop with no public URL. Someone @-mentions the bot or sends it a direct
message, the bot calls the agent over kagent's A2A endpoint, and the answer
comes back in the Slack thread.

```
Slack  --(Socket Mode websocket)-->  slack-bot  --(A2A SendMessage)-->  kagent-controller  -->  agent on Substrate
  ^                                     |
  +------------- reply in thread -------+
```

The code is in [`triggers/bridge/cmd/slack-bot`](../bridge/cmd/slack-bot) and
[`triggers/bridge/internal/slackbot`](../bridge/internal/slackbot). It ships in
the same image as the trigger bridge.

## Set it up (about five minutes)

Use a workspace you can install apps in; a free sandbox workspace is fine.

1. Create the app from [`manifest.yaml`](manifest.yaml), either way:
   - `make slack-app`, which uses the [Slack CLI](#with-the-slack-cli) and
     opens the app's settings for the next two steps, or
   - by hand: <https://api.slack.com/apps>, **Create New App**, **From a
     manifest**, pick the workspace, and paste the file.
2. **Basic Information** -> **App-Level Tokens** -> **Generate Token and
   Scopes**, add the `connections:write` scope. Copy the `xapp-...` token.
3. **Install App** -> **Install to Workspace**. Copy the **Bot User OAuth
   Token** (`xoxb-...`).
4. Put both in `.env`:

   ```bash
   SLACK_BOT_TOKEN=xoxb-...
   SLACK_APP_TOKEN=xapp-...
   ```

5. Tilt reloads on its own: the `secrets` resource stores the tokens as the
   `kagent-triggers/slack-bot` Secret and the `slack-bot` resource appears.
   Without Tilt: `make secrets`, then
   `kubectl apply -k triggers/slack/deploy` (the image comes from Tilt's
   `trigger-bridge` build).
6. In Slack, invite the bot to a channel (`/invite @acme-agents`) or open a DM
   with it.

The tokens only live in `.env` (gitignored) and in that Secret. Remove them
from `.env` and the Secret is deleted and the bot stops.

## With the Slack CLI

`make slack-app` needs a current [Slack CLI](https://docs.slack.dev/tools/slack-cli/)
(4.x; Homebrew's `slack-cli` cask is too old). It is interactive: it logs you
in if needed, asks for the workspace, creates the app from `manifest.yaml`,
installs it, and opens the app's settings so you can copy the two tokens.

Run it again after editing `manifest.yaml` and it updates the same app
instead of making a new one. The CLI remembers the app in
`triggers/slack/.slack/`, which is gitignored apart from `hooks.json`.
`SLACK_APP_ENV=local make slack-app` makes a separate "(local)" copy.

The bot uses Socket Mode, so the manifest holds no URLs today and Slack needs
no tunnel to reach it. If you add something Slack must call over HTTP (a
request URL for events, slash commands or an OAuth redirect), put the URL in
`manifest.yaml` and re-run `make slack-app` whenever the tunnel address
changes.

## Talk to it

| You write | Who answers |
|---|---|
| `@acme-agents how many PTO days do I get?` | the concierge, which asks People Ops |
| `@acme-agents finance: can I expense a $70 dinner?` | finance-ops directly (an alias) |
| `@acme-agents design: a blog header about smart routing` | brand-designer, which replies with a link to the image |
| a DM: `it: my laptop won't connect to the VPN` | it-helpdesk |
| a reply in the bot's thread, no mention | the same agent and the same kagent Session, so it remembers the thread |
| `@acme-agents help` | the list of aliases |

While an agent works, the bot puts :eyes: on your message, then
:white_check_mark: (or :x: on an error).

### Tool approvals

When a run pauses for a human approval (any MCP tool binding with
`requireApproval: true`, such as Stripe writes or `k8s_scale`), the bot posts
the pending calls, with their arguments, and **Approve** and **Reject**
buttons. A click answers the same kagent task and the bot posts the result in
the thread, or the next approval if the run pauses again. Nothing is specific to
a tool or an MCP server: the bot lists whatever kagent reports.

- **Approve** or **Reject** decides every call in the pause. When several
  calls pause together, each gets its own Approve or Reject choice and
  **Submit choices** sends them, so you can allow one and refuse another.
- **Reason, if you reject.** Each approval has an optional text box. Whatever
  you type goes to kagent as the `rejection_reason`, and the agent reads it
  ("Tool call was rejected by user. Reason: ..."). With nothing typed, the
  reason is "Rejected in Slack by <user ID>".
- **Show full arguments.** Arguments are cut to 600 characters in the
  message. When that hides anything, a button opens a modal with every call's
  full arguments, read again from kagent.
- Only the person who asked can click by default. The button carries their
  Slack user ID (set when the run was posted, never taken from the click).
  Anyone else gets an ephemeral message that only they see, nothing is sent
  to kagent, and the buttons stay for the right person.
- **Who else may decide.** `approvers` (Slack user IDs) and `approverGroups`
  (Slack user group IDs, `S...`; membership is read from Slack at each click,
  with `usergroups:read`) in [`deploy/base/slack.yaml`](deploy/base/slack.yaml) add
  people who can decide any run; `requesterCanApprove: false` leaves only
  them. `agentApprovals` sets the same three for one agent, so Stripe writes
  can need Finance while `k8s_scale` needs on-call. The same rule decides who
  may answer an agent's questions and stop its runs.
- Every decision is logged by the bot as `approval decision` with `user`,
  `requester`, `agent`, `session_id`, `task_id`, `decision` and `at` (UTC).
  A refused click is logged as `approval click denied` with the same fields.
- After the click the original message becomes "Approved by @user",
  "Rejected by @user" or "Decided by @user: 1 approved, 2 rejected" (with the
  reason), without buttons, and the result is posted in the thread.
- **Nobody answers.** With `approvalReminderAfter` the requester is mentioned
  in the thread; with `approvalTimeout` the call is rejected ("fail closed")
  and the message says so. Both are off unless set, and a pause already decided
  in the kagent UI is left alone. With `STATE_DIR` set (the deployment mounts
  a small volume there), pending approvals are kept on disk and their timers
  are armed again after a restart; one whose timeout passed meanwhile is
  rejected straight away.
- **A run with no Slack requester** (one a webhook or an Event started and a
  caller hands to `Handler.PresentUnowned`) is posted to
  `SLACK_APPROVAL_FALLBACK_CHANNEL` and only `SLACK_APPROVAL_FALLBACK_OWNER` (a
  Slack user ID) may decide it; `approvers` do not apply. Set both in the `env` of
  [`deploy/base/slack-bot.yaml`](deploy/base/slack-bot.yaml). With either unset such a
  pause is only logged. The trigger bridge hands its runs to the bot, see
  [Files, long answers and starting over](#files-long-answers-and-starting-over).
- A rejection tells the agent "Rejected in Slack by <user ID>", so it can say so.
- **Work handed to another agent.** The concierge starts `coder` as a separate
  agent with the kagent API's `invoke_agent` tool, so when `coder` pauses the
  concierge's own run has already finished. The bot reads that hand-off from
  the run's recorded tool calls (not from the reply text), fetches the paused
  task from kagent, and posts its buttons as `coder` in place of the
  concierge's reply. The decision goes to `coder`; the thread stays with the
  concierge.
- **Which hand-offs get buttons.** Since kagent 1.1.0 a hand-off with
  `invoke_agent` no longer asks the other agent for a typed approval request.
  An agent on the Claude or Codex harness (`coder`, today the only hand-off
  target) sends one anyway, so its buttons appear in the thread. An agent on
  the kagent runtime pauses with text only: the bot posts the handing-off
  agent's reply, and the call is approved in the kagent UI.
- **A call that waits on a sign-in link.** On kagent 1.1.0 an MCP server can
  ask the person to open a link (MCP URL elicitation), usually to sign in.
  When that happens in the same pause as other calls, the call's row shows
  which server asks (the name kagent has it configured under) and the link,
  and **Approve** reads **I signed in, continue** (**I signed in, approve all**
  for several calls): approving such a call tells kagent the person finished
  at the link, and the call runs again. Open the link before you click. A link
  that is not `https`, or `http` on a loopback host, or that carries a user
  name, is never shown (kagent's own `ValidateElicitationURL` rule).
- If the pause can't be read as an approval or a question, the reply shows the
  pause's own text, says the agent is waiting for your input, and links the
  kagent UI (`uiURL`).
- Enabling this turns on **Interactivity** in the app. Run `make slack-app`
  again for an existing app (or switch it on under *Interactivity & Shortcuts*);
  Socket Mode needs no request URL.
- The bot asks kagent for the typed request by sending the
  `https://kagent.dev/extensions/hitl/v1` extension in `A2A-Extensions`, and
  answers with a `tool_approval_response` on the same task and context, as
  described in kagent's `docs/architecture/human-in-the-loop.md` (checked
  against v1.1.0).

### Agent questions

When an agent calls kagent's built-in `ask_user` tool, the run pauses with
one or more questions. The bot posts them as a form in the thread:

- a free-text question gets a text box, a single choice gets radio buttons,
  several choices get checkboxes, and more than 10 choices get a select menu;
- **Submit** sends an `ask_user_response` with one answer per question, in
  the order asked, on the same kagent task, and the form becomes a record of
  who answered what;
- the bot reads the question again from kagent before sending, so a form for
  a question that was already answered (in the kagent UI, say) says so instead;
- a form with an unanswered question is not sent; only the person who
  clicked sees what is missing;
- the same people who may decide an approval may answer (the requester, plus
  `approvers`); anyone else gets an ephemeral refusal;
- when the run waits on **one free-text question**, a plain reply in the
  thread is taken as the answer. A plain message is never forwarded to a
  paused run, because kagent would drop the pending question;
- questions from an agent the thread's agent handed work to (concierge to
  coder) are shown the same way, and the answer goes to that agent.

### Progress, stop and retry

The bot follows each run as it happens (A2A `SendStreamingMessage`), so a
thread never sits silent:

- **Tool steps.** Each tool call the agent makes shows as a step card under
  the thread (Slack's streaming message: "Calling stripe_api_read", "Asking
  people-ops" for a hand-off), ticked off as it finishes, and the thread's
  status names the current step. A run that calls no tools shows only the
  answer. Where Slack refuses a streaming message, the steps go in one plain
  message that is edited in place.
- **Stop.** After 15 seconds the thread gets a **Stop** button. Typing `stop`
  in the thread, or Slack's own stop control on an agent thread
  (`agent_session_stopped`), does the same: the bot cancels the kagent task
  (`CancelTask`) and says who stopped it. The same people who may approve the
  run's tool calls may stop it.
- **One run at a time.** A message sent while the thread's agent is still
  working gets an hourglass and runs when the current one finishes, in order.
  kagent would otherwise refuse it after 10 seconds.
- **Long runs.** Streams have no time limit. If the connection drops, the bot
  subscribes to the task again (`SubscribeToTask`), then reads it
  (`GetTask`), so the answer still arrives.
- **Errors.** A failed message gets a **Retry** button for the person who
  sent it. A busy Session (`KAGENT_SEND_NOT_ACCEPTED`) is retried quietly for
  up to two minutes first.

### Files, long answers and starting over

- **Files in.** Files shared with a message (CSV, JSON, YAML, Markdown,
  text, HTML, images, PDF and Office documents, the same types the kagent UI
  accepts, up to 5 files of 10 MB each) go to the agent as A2A file parts.
  Anything else is left out, and only the sender is told which file and why.
- **Long answers.** An answer over 3,500 characters is split into several
  messages at paragraph breaks, keeping code blocks closed. Over 12,000, the
  start is shown and the whole answer is attached as a Markdown file.
- **Files out.** Files in an agent's artifacts are uploaded to the thread;
  links to files are listed under the answer.
- **Start over.** Typing `new` (or `reset`) in a thread starts a fresh
  kagent Session with the same agent, and stays that way after a restart.
- **`/agents`.** Shows a menu of the agents the bot routes to. Picking one
  posts a message to reply under, and that thread talks to that agent.
- **Runs that webhooks and Events start.** The trigger bridge hands each
  run that is still going to the bot (`POST /watch` on the `slack-bot`
  Service, `SLACK_BOT_WATCH_URL` in the bridge). When such a run pauses, its
  approval or question is posted to `SLACK_APPROVAL_FALLBACK_CHANNEL` for
  `SLACK_APPROVAL_FALLBACK_OWNER`. Set `SLACK_BOT_WATCH_TOKEN` on both to
  require a shared token.

## Sign-in

With `LAB_IDENTITY` set in `.env` (`demo` or `locked`), Tilt deploys the bot
from [`deploy/identity`](deploy/identity) and every person talks to the agents
as themselves: the bot asks the access broker (`platform/access-broker`) for
their company token before each call to kagent. Nobody reaches an agent
without signing in. A person's calls go through oauth2-proxy
(`identity.gatewayURL` in [`identity.yaml`](deploy/identity/identity.yaml)),
so their traffic reaches kagent only through it; the bot's own calls as its
ServiceAccount, which the proxy refuses, still go to the controller
(`gatewayURL`).

What people see:

- The first time someone asks anything, they get a message only they can see:
  **Sign in to Acme**, with a button. Their question is not lost: the bot
  keeps it for 10 minutes (the link's lifetime), at most 5 per person.
- The button opens the broker, which sends them to Keycloak. After they log in
  the broker checks that the Keycloak account's email is the one on their
  Slack profile, and tells the bot (`POST /identity/events` on the bot's port
  8080). The bot asks the broker to confirm, says "You're signed in as ..."
  and answers the waiting question in its thread, without retyping. A
  question that waited longer than 10 minutes is dropped, and they are told to
  ask again.
- When a sign-in ends (Keycloak refused the refresh, or they signed out), the
  next message gets **Your sign-in ended. Sign in again**.
- If the broker cannot be reached, they get the usual error with Retry, not
  a sign-in prompt.
- Approve and Reject on a run are sent with the requester's own sign-in. If
  it has ended, whoever clicked is told that `<@requester> needs to sign in
  again before this can be decided`, and the buttons stay.

**One Session per thread and person.** kagent lets only a Session's owner
continue it, so in identity mode each person in a thread has their own
Session (the bot's map key is `channel/thread/person`, and each answer's
`agentlab_turn` tag carries the person's Slack ID as `user`, so a restart
picks every person's Session up again). The thread still runs one turn at a
time. When Bob replies in Alice's thread, mention or not, the bot answers him
with the agent the thread is with (the newest Session of anyone in it, so a
`people:` thread stays with people-ops), in a new Session that starts with
the thread so far (the last 30 messages, at most 6,000 characters, without
the bot's status messages) and tells him, only him: "You're joining <@alice>'s thread. I've given the agent the thread so
far; your answers use your own access." `new` starts over only the Session of
whoever typed it. Work the concierge hands to another agent (`code:` to
`coder`) is read and decided according to who kagent makes the owner of the
child Session. The concierge's `kagent-agents` server calls kagent through
the proxy and passes the person's token on (`agents/company/identity`). With
`LAB_IDENTITY=locked` (`identity.tokenOnly`, below) kagent takes the owner
from that token, so the child is the person's: the bot reads it and sends
its approvals and answers with the requester's own token, and their sign-in
must still be valid when someone clicks. In `demo` mode kagent reads only
`X-User-Id`, which the runtime does not send, so the child belongs to the
shared `userID`, and the bot reads and decides it as that user.

**Tokens, not headers.** In `demo` mode a person's request carries their
token and their email as `X-User-Id`: kagent is still `insecure` and reads
only the header, so it files each person's Sessions under their email, while
company-kb and the proxy go by the token. With `LAB_IDENTITY=locked` kagent
runs in `trusted-proxy` mode and knows the caller only from the token, so
the bot sends the token alone: Tilt deploys it from
[`identity/triggers/slack-locked`](../../identity/triggers/slack-locked),
which adds [`deploy/locked`](deploy/locked) and its `identity.tokenOnly:
true`. The ServiceAccount's requests never carry `X-User-Id`. A thread
started before a switch of mode belongs to another kagent owner and cannot be
continued: the bot then starts a new conversation with the thread so far,
tells the person in one line (_I couldn't continue your earlier conversation
with ..._), and carries on there. An approval or question card from before
the switch can no longer be decided; clicking it replaces the card with
_This request belongs to an earlier conversation ... Ask again._

**Runs nobody in Slack started.** The trigger bridge sends kagent a token of
its Kubernetes ServiceAccount (audience `kagent-invocation`) instead of a
user header, so kagent owns the runs it starts (webhooks, Events, timers) by
that account. The bot runs as the same `trigger-bridge` ServiceAccount, with
its own projected token at `/var/run/secrets/kagent/token`
(`KAGENT_SA_TOKEN_FILE`), and uses it to follow those runs and to send the
fallback owner's decisions: only a Session's owner may touch it. The bot still
mounts no Kubernetes API token.

The bot needs two more scopes for this, `users:read` and `users:read.email`
(the profile email is how a Slack person is matched to their company
account). They are in [`manifest.yaml`](manifest.yaml): run `make slack-app`
again (it pushes the manifest through `hack/slack-manifest.sh`) and
**reinstall the app** to the workspace when Slack asks, once. Without them the
bot answers a sign-in with "I couldn't read an email address on your Slack
profile".

The lab has two test people, `alice` (group `people-ops`) and `bob`
(`finance`), created in Keycloak by `hack/keycloak.sh` with the emails in
`LAB_ALICE_EMAIL` and `LAB_BOB_EMAIL` and the password in `LAB_USER_PASSWORD`.
Each email must be the profile email of a Slack account in the test
workspace; sign in to Keycloak as the person whose email matches the Slack
account you are using.

Without `LAB_IDENTITY` none of this is deployed and the bot behaves as above.

### Connected accounts (Linear)

Some agents reach a vendor as the person who asked: in identity mode with
`LINEAR_PER_USER` set, `project-coordinator`'s Linear tools go through the
access broker, which calls Linear with that person's own Linear account. Each
person connects their account once.

- **Connect after an answer.** When a run needed Linear and the person has not
  connected it, the broker records that. After posting the answer the bot asks
  the broker what the turn was missing (`POST /v1/users/{team}/{user}/missing/claim`,
  since the turn started) and sends the person, only them: "This answer didn't
  use Linear because your Linear account isn't connected." with a **Connect
  Linear** button. The button appears because the broker recorded the miss,
  never because of the model's wording. The link works once and lasts 10
  minutes. A run that needed Linear only after an approval or an answer
  resumed it gets the same offer once the resumed answer is posted (claimed
  since the resume started), with Connect only: there is no question of
  theirs to run again, so they ask again once connected.
- **Run again.** The connect page shows which company account the Linear
  account is linked to. After they approve in Linear, the broker tells the bot
  (`vendor_connected` on `POST /identity/events`), the bot confirms it with
  the broker, and posts **Linear is connected.** with **Run again**. Run again
  sends the same question to the same agent, in the same thread and Session,
  with a message ID of its own (kagent 1.1.0 would otherwise return the first
  run's task). It works once, only for the person who asked, and for an hour
  after the answer; after that it asks them to ask again.
- **`/agents connections`** shows whether you are signed in and as whom, and
  each vendor: connected (since when, which scopes) with **Disconnect**, or
  not connected with **Connect**. **Sign out** asks for confirmation, then
  ends your company sign-in and disconnects every vendor. The list is only
  yours: nobody else can use its buttons.
- **`/agents connect linear`** gives you a Connect link before you ask
  anything.
- **`/agents signout`** signs you out at once (company sign-in and every
  vendor). The bot also forgets the messages it was holding for you and your
  thread Sessions, so your next message asks you to sign in.
- Disconnecting, revoking the app in Linear's own settings (the broker sees
  Linear refuse the token) and signing out all lead back to **Connect Linear**
  on the next question that needs it.

The usage hint for these is in [`manifest.yaml`](manifest.yaml); run
`make slack-app` to push it. Without `LAB_IDENTITY` there are no
subcommands: `/agents`, with or without text, opens the agent menu.

## Configure routing

[`deploy/base/slack.yaml`](deploy/base/slack.yaml) is the whole configuration. Saving it
rolls the bot.

- `defaultAgent`: who gets anything nothing else claims.
- `aliases`: `name: namespace/agent`. A message that starts with `name:` goes
  to that agent. The connector agents have aliases too, which answer only when
  their connector is on.
- `channels`: send everything in one channel to one agent, by channel ID, for
  example an `#ask-people` channel that always reaches People Ops.
- `userIDMode`: `shared` runs every Slack conversation as one kagent user, so
  you can see them all in the kagent UI. `perSlackUser` gives each Slack user
  their own kagent user (`slack:U0123...`), which is how you would keep one
  person's sessions away from another's. `identity` (set by the
  [`deploy/identity`](deploy/identity) overlay when `LAB_IDENTITY` is in
  `.env`) asks the access broker for each person's own token before every call
  to kagent and sends it as `Authorization: Bearer`, with their email as
  `X-User-Id`; runs that no Slack person started keep `userID`. The overlay
  lays [`identity.yaml`](deploy/identity/identity.yaml) over `slack.yaml` and
  gives the bot `ACCESS_BROKER_URL` and `BROKER_BOT_TOKEN` (Secret
  `slack-bot-broker`). The bot never stores a token; it asks the broker each time.
- `approvers`, `requesterCanApprove`, `approvalReminderAfter`, `approvalTimeout`: who may click Approve or Reject and what happens when nobody does, see
  [Tool approvals](#tool-approvals).

## How it behaves

- **One Slack thread is one kagent Session.** The bot keeps the thread ->
  contextId map in memory for `threadTTL` (24h), and tags each answer it posts
  with Slack message metadata (`agentlab_turn`: the agent and the Session).
  After a restart, or past the TTL, a reply in the thread is matched to its
  Session again from that tag (`conversations.replies`, with the history
  scopes the app already has). A thread with no tag is looked up at most once
  every 10 minutes.
- **No double runs.** Slack redelivers events it thinks were missed. The bot
  acks every event first and derives the A2A `messageId` from the channel and
  message timestamp, and kagent drops a message it has already seen.
- **One replica.** Socket Mode spreads events across connections, and the
  in-memory maps (duplicate events, pending free-text questions) are per pod. Keep `replicas: 1`, or move the map to a store.
  Approval buttons carry their own state, so a pending approval still works
  after a restart.
- **An agent that waits for a sign-in.** When a run pauses on one sign-in link
  alone (kagent 1.1.0 `auth-required` with a `url_elicitation_request`), the
  bot posts which server asks and the link, once, and points to the kagent UI
  to continue after signing in; the bot has no button for that yet. Replying
  in the thread declines the request instead, and kagent gives the agent your
  reply as the reason, so you can send it another way.
- **Retry sends a new message.** kagent 1.1.0 returns the earlier task when a
  `messageId` repeats in a Session, so each **Retry** press adds `/retry-N` to
  the id the bot derives; the run is really asked again.
- **Formatting.** Agents answer in Markdown; the bot converts headings, bold
  and links to Slack's mrkdwn and signs each reply with the agent's name.
- **Who is answering.** Each answer is posted under the agent's name
  (`finance-ops`) instead of the bot's. In a direct message, the thread is
  also titled `finance-ops: <start of the question>`, and retitled when an
  alias hands the thread to another agent. The name is the agent the bot
  called: when the concierge asks People Ops, the reply still says
  `concierge`, because the bot only sees the concierge's answer.
- **Working indicator.** In DMs and channel threads alike the bot sets the
  thread's status to "is working on it..." while the agent works, with a few
  rotating lines that name the agent (`loadingMessages` in
  [`deploy/base/slack.yaml`](deploy/base/slack.yaml)), and clears it when the answer is
  posted or the call fails. The same happens after an Approve or Reject click,
  while the run resumes. If Slack refuses the call (a missing scope, an app
  made from an older manifest), the bot logs one `thread status failed` warning
  per error; set `LOG_LEVEL=debug` to see every call.
- **Scopes for that.** The sender name needs `chat:write.customize`, the
  title needs `assistant:write` plus the manifest's `agent_view`, and the
  status needs `chat:write` (Slack accepts it in channels since March 2026). An app made
  from an older manifest keeps working without them, with the bot's own name
  and no titles; run `make slack-app` again to add them.

## Not tested here

The unit tests (`go test -race ./...` in `triggers/bridge`) run the handler
against a fake Slack and a real A2A server (a2a-go's JSON-RPC handler, the one
kagent's gateway uses), including streaming, cancel, approvals, questions,
files and restarts. Nothing here has met a live Slack workspace or a real
kagent pause yet, so the first real run is the test of the manifest, the
scopes, Slack's streaming messages and the payloads kagent 1.1.0 sends.

Checklist for that first run:

- DM a question, then @mention the bot in a channel: the status and step
  cards show in both, and clear when the answer is posted.
- Ask the concierge something it hands to people-ops: a step card names it.
- A Stripe write: approve one call; reject one with a reason and see the
  agent repeat it. coder pausing on two writes: approve one, reject the other.
- An agent asks a single-choice, a multi-choice and a free-text question;
  then one free-text question answered by typing in the thread.
- Stop a long run with the Stop button, by typing `stop`, and with Slack's
  own stop control.
- Send a follow-up while the agent works; restart the bot pod mid-thread and
  reply again; let a pending approval time out across a restart.
- A long answer, a shared CSV, `new` in a thread and `/agents`.
- With the GitHub connector on, `code: add a line to the README in
  <owner>/<repo>`: the concierge hands off to `coder`, and the Approve and
  Reject buttons for `create_branch` appear in the thread.
- Make a turn fail (stop the model key for a moment), then press Retry twice:
  each press runs the question again, and the bot log shows three different
  message IDs.
- Identity mode with `LINEAR_PER_USER`: as Bob, `projects: which of my Mobile
  issues are late?` shows the answer and an only-you **Connect Linear**;
  approve in Linear, press **Run again**, and the answer lists Bob's issues
  (the bot log shows a new message ID). Then `/agents connections`, press
  Disconnect, ask again: Connect returns. `/agents signout`: the next message
  asks for Sign in. Slack showing an only-you URL button inside a thread, and
  the list being replaced in place after Disconnect, are spike S6 items.
