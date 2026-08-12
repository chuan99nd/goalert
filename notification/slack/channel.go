package slack

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackutilsx"
	"github.com/target/goalert/config"
	"github.com/target/goalert/notification"
	"github.com/target/goalert/notification/nfydest"
	"github.com/target/goalert/permission"
	"github.com/target/goalert/util/log"
	"github.com/target/goalert/validation"
)

type ChannelSender struct {
	cfg Config

	chanCache *ttlCache[string, *Channel]
	listCache *ttlCache[string, []Channel]
	ugCache   *ttlCache[string, []slack.UserGroup]

	botInfoCache  *ttlCache[string, *slack.AuthTestResponse]
	teamInfoCache *ttlCache[string, *slack.TeamInfo]
	userInfoCache *ttlCache[string, *slack.User]
	ugInfoCache   *ttlCache[string, UserGroup]

	listMx sync.Mutex
	chanMx sync.Mutex
	teamMx sync.Mutex

	teamInfoMx sync.Mutex

	recv notification.Receiver
}

const (
	colorClosed  = "#218626"
	colorUnacked = "#862421"
	colorAcked   = "#867321"
)

var (
	_ nfydest.MessageSender       = &ChannelSender{}
	_ notification.ReceiverSetter = &ChannelSender{}
)

func NewChannelSender(ctx context.Context, cfg Config) (*ChannelSender, error) {
	if cfg.Client == nil {
		return nil, errors.New("http client is required")
	}

	return &ChannelSender{
		cfg: cfg,

		listCache: newTTLCache[string, []Channel](250, time.Minute),
		chanCache: newTTLCache[string, *Channel](1000, 15*time.Minute),
		ugCache:   newTTLCache[string, []slack.UserGroup](1000, time.Minute),

		botInfoCache:  newTTLCache[string, *slack.AuthTestResponse](1, 15*time.Minute),
		teamInfoCache: newTTLCache[string, *slack.TeamInfo](1, 15*time.Minute),
		userInfoCache: newTTLCache[string, *slack.User](1000, 15*time.Minute),
		ugInfoCache:   newTTLCache[string, UserGroup](1000, 15*time.Minute),
	}, nil
}

func (s *ChannelSender) SetReceiver(r notification.Receiver) {
	s.recv = r
}

// Channel contains information about a Slack channel.
type Channel struct {
	ID     string
	Name   string
	TeamID string

	IsArchived bool
}

func (c Channel) AsField() nfydest.FieldValue {
	return nfydest.FieldValue{
		Value: c.ID,
		Label: c.Name,
	}
}

// User contains information about a Slack user.
type User struct {
	ID     string
	Name   string
	TeamID string
}

// Team contains information about a Slack team.
type Team struct {
	ID      string
	Domain  string
	Name    string
	IconURL string
}

func (t Team) ChannelLink(id string) string {
	var u url.URL

	u.Host = t.Domain + ".slack.com"
	u.Scheme = "https"
	u.Path = "/archives/" + url.PathEscape(id)

	return u.String()
}

func (t Team) UserLink(id string) string {
	var u url.URL

	u.Host = t.Domain + ".slack.com"
	u.Scheme = "https"
	u.Path = "/team/" + url.PathEscape(id)

	return u.String()
}

func rootMsg(err error) string {
	if err == nil {
		return ""
	}
	unwrapped := errors.Unwrap(err)
	if unwrapped == nil {
		return err.Error()
	}

	return rootMsg(unwrapped)
}

func mapError(ctx context.Context, err error) error {
	switch rootMsg(err) {
	case "channel_not_found":
		return validation.NewFieldError("ChannelID", "Channel does not exist, is archived, or is private (invite goalert bot).")
	case "missing_scope", "invalid_auth", "account_inactive", "token_revoked", "not_authed":
		log.Log(ctx, err)
		return validation.NewFieldError("ChannelID", "Permission Denied.")
	}

	return err
}

func (s *ChannelSender) ValidateChannel(ctx context.Context, id string) error {
	err := permission.LimitCheckAny(ctx, permission.User, permission.System)
	if err != nil {
		return err
	}

	if id == "" {
		return validation.NewGenericError("Channel is required.")
	}

	s.chanMx.Lock()
	defer s.chanMx.Unlock()
	res, ok := s.chanCache.Get(id)
	if !ok {
		res, err = s.loadChannel(ctx, id)
		if err != nil {
			if rootMsg(err) == "channel_not_found" {
				return validation.NewGenericError("Channel does not exist, is archived, or is private (invite goalert bot).")
			}

			return err
		}
		s.chanCache.Add(id, res)
	}

	if res.IsArchived {
		return validation.NewGenericError("Channel is archived.")
	}

	return nil
}

// Channel will lookup a single Slack channel for the bot.
func (s *ChannelSender) Channel(ctx context.Context, channelID string) (*Channel, error) {
	err := permission.LimitCheckAny(ctx, permission.User, permission.System)
	if err != nil {
		return nil, err
	}

	s.chanMx.Lock()
	defer s.chanMx.Unlock()
	res, ok := s.chanCache.Get(channelID)
	if !ok {
		ch, err := s.loadChannel(ctx, channelID)
		if err != nil {
			return nil, mapError(ctx, err)
		}
		s.chanCache.Add(channelID, ch)
		return ch, nil
	}

	return res, nil
}

func (s *ChannelSender) Team(ctx context.Context, id string) (t *Team, err error) {
	s.teamInfoMx.Lock()
	defer s.teamInfoMx.Unlock()

	info, ok := s.teamInfoCache.Get(id)
	if ok {
		url, _ := info.Icon["image_44"].(string)
		return &Team{
			ID:      info.ID,
			Name:    info.Name,
			IconURL: url,
			Domain:  info.Domain,
		}, nil
	}

	err = s.withClient(ctx, func(c *slack.Client) error {
		info, err := c.GetTeamInfoContext(ctx)
		if err != nil {
			return err
		}

		url, _ := info.Icon["image_44"].(string)
		t = &Team{
			ID:      info.ID,
			Name:    info.Name,
			IconURL: url,
			Domain:  info.Domain,
		}

		s.teamInfoCache.Add(id, info)
		return nil
	})

	return t, err
}

func (s *ChannelSender) TeamID(ctx context.Context) (string, error) {
	info, err := s.tokenInfo(ctx)
	if err != nil {
		return "", fmt.Errorf("lookup team ID for token: %w", err)
	}

	return info.TeamID, nil
}

func (s *ChannelSender) loadChannel(ctx context.Context, channelID string) (*Channel, error) {
	teamID, err := s.TeamID(ctx)
	if err != nil {
		return nil, fmt.Errorf("lookup team ID: %w", err)
	}

	return s.chanCache.GetOrFill(channelID, func() (*Channel, error) {
		ch := &Channel{TeamID: teamID}
		err = s.withClient(ctx, func(c *slack.Client) error {
			resp, err := c.GetConversationInfoContext(ctx,
				&slack.GetConversationInfoInput{
					ChannelID: channelID,
				})
			if err != nil {
				return err
			}

			ch.ID = resp.ID
			ch.Name = "#" + resp.Name
			ch.IsArchived = resp.IsArchived

			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("lookup conversation info: %w", err)
		}
		return ch, nil
	})
}

// ListChannels will return a list of channels visible to the slack bot.
func (s *ChannelSender) ListChannels(ctx context.Context) ([]Channel, error) {
	err := permission.LimitCheckAny(ctx, permission.User, permission.System)
	if err != nil {
		return nil, err
	}

	cfg := config.FromContext(ctx)
	s.listMx.Lock()
	defer s.listMx.Unlock()
	res, ok := s.listCache.Get(cfg.Slack.AccessToken)
	if !ok {
		chs, err := s.loadChannels(ctx)
		if err != nil {
			return nil, mapError(ctx, err)
		}
		ch2 := make([]Channel, len(chs))
		copy(ch2, chs)
		s.listCache.Add(cfg.Slack.AccessToken, ch2)
		return chs, nil
	}

	cpy := make([]Channel, len(res))
	copy(cpy, res)

	return cpy, nil
}

func (s *ChannelSender) loadChannels(ctx context.Context) ([]Channel, error) {
	teamID, err := s.TeamID(ctx)
	if err != nil {
		return nil, fmt.Errorf("lookup team ID: %w", err)
	}

	n := 0
	var channels []Channel
	var cursor string
	for {
		n++
		if n > 10 {
			return nil, errors.New("abort after > 10 pages of Slack channels")
		}

		err = s.withClient(ctx, func(c *slack.Client) error {
			respChan, nextCursor, err := c.GetConversationsForUserContext(ctx, &slack.GetConversationsForUserParameters{
				ExcludeArchived: true,
				Types:           []string{"private_channel", "public_channel"},
				Limit:           200,
				Cursor:          cursor,
			})
			if err != nil {
				return err
			}

			cursor = nextCursor

			for _, rCh := range respChan {
				ch := Channel{
					ID:     rCh.ID,
					Name:   "#" + rCh.Name,
					TeamID: teamID,
				}
				channels = append(channels, ch)
				s.chanCache.Add(ch.ID, &ch)
			}

			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("list channels: %w", err)
		}

		if cursor == "" {
			break
		}
	}

	return channels, nil
}

func alertLink(ctx context.Context, id int, summary string) string {
	cfg := config.FromContext(ctx)
	path := fmt.Sprintf("/alerts/%d", id)
	return fmt.Sprintf("<%s|Alert #%d: %s>", cfg.CallbackURL(path), id, slackutilsx.EscapeMessage(summary))
}

const (
	alertResponseBlockID  = "block_alert_response"
	alertCloseActionID    = "action_alert_close"
	alertAckActionID      = "action_alert_ack"
	alertEscalateActionID = "action_alert_escalate"
	linkActActionID       = "action_link_account"
)

// alertBlockInfo carries the rich context used to render an alertmanager-style
// Slack message. ServiceName, Details, and Meta are optional.
type alertBlockInfo struct {
	CallbackID  string
	AlertID     int
	Summary     string
	Details     string
	ServiceName string
	LogEntry    string
	State       notification.AlertState
	Meta        map[string]string
}

// alertMsgOption returns the slack.MsgOption for an alert-type message.
// The legacy positional signature is preserved for callers that don't have
// extra context (status updates).
func alertMsgOption(ctx context.Context, callbackID string, id int, summary, logEntry string, state notification.AlertState) slack.MsgOption {
	return alertMsgOptionRich(ctx, alertBlockInfo{
		CallbackID: callbackID,
		AlertID:    id,
		Summary:    summary,
		LogEntry:   logEntry,
		State:      state,
	})
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max-1] + "\u2026"
}

// markdownLinkRE matches markdown-style links: [text](url)
var markdownLinkRE = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)

// markdownToSlackMrkdwn converts a small subset of common markdown into Slack
// mrkdwn so alert details render natively (clickable links, headings as bold)
// rather than as escaped text inside a code block.
func markdownToSlackMrkdwn(s string) string {
	// Strip any embedded `## Payload\n```json ... ``` blob to keep messages clean.
	if i := strings.Index(s, "## Payload"); i != -1 {
		s = strings.TrimRight(s[:i], "\n ")
	}
	// Convert markdown links to slack mrkdwn links: <url|text>
	s = markdownLinkRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := markdownLinkRE.FindStringSubmatch(m)
		if len(sub) != 3 {
			return m
		}
		text := strings.TrimSpace(sub[1])
		link := strings.TrimSpace(sub[2])
		// Slack mrkdwn link syntax: <url|text>. Pipes/angles inside text break it.
		text = strings.NewReplacer("|", "/", "<", "(", ">", ")").Replace(text)
		return fmt.Sprintf("<%s|%s>", link, text)
	})
	// Promote markdown headings (## Heading) to bold lines.
	var out strings.Builder
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimLeft(line, " ")
		switch {
		case strings.HasPrefix(t, "### "):
			out.WriteString("*" + strings.TrimSpace(strings.TrimPrefix(t, "### ")) + "*\n")
		case strings.HasPrefix(t, "## "):
			out.WriteString("*" + strings.TrimSpace(strings.TrimPrefix(t, "## ")) + "*\n")
		case strings.HasPrefix(t, "# "):
			out.WriteString("*" + strings.TrimSpace(strings.TrimPrefix(t, "# ")) + "*\n")
		default:
			out.WriteString(line + "\n")
		}
	}
	return strings.TrimRight(out.String(), "\n")
}

func alertMsgOptionRich(ctx context.Context, info alertBlockInfo) slack.MsgOption {
	cfg := config.FromContext(ctx)

	// Header / title
	var stateLabel string
	var color string
	switch info.State {
	case notification.AlertStateAcknowledged:
		stateLabel = "\U0001F7E1 ACKNOWLEDGED"
		color = colorAcked
	case notification.AlertStateClosed:
		stateLabel = "\u2705 CLOSED"
		color = colorClosed
	default:
		stateLabel = "\U0001F534 FIRING"
		color = colorUnacked
	}

	headerText := fmt.Sprintf("*%s* \u2014 %s", stateLabel, alertLink(ctx, info.AlertID, info.Summary))
	blocks := []slack.Block{
		slack.NewSectionBlock(
			slack.NewTextBlockObject("mrkdwn", headerText, false, false), nil, nil),
	}

	// Service / Source / Started fields
	var fields []*slack.TextBlockObject
	if info.ServiceName != "" {
		fields = append(fields, slack.NewTextBlockObject("mrkdwn", "*Service*\n"+slackutilsx.EscapeMessage(info.ServiceName), false, false))
	}
	if src := info.Meta["source"]; src != "" {
		fields = append(fields, slack.NewTextBlockObject("mrkdwn", "*Source*\n"+slackutilsx.EscapeMessage(src), false, false))
	}
	if sev := info.Meta["severity"]; sev != "" {
		fields = append(fields, slack.NewTextBlockObject("mrkdwn", "*Severity*\n"+slackutilsx.EscapeMessage(sev), false, false))
	}
	fields = append(fields, slack.NewTextBlockObject("mrkdwn", "*Started*\n<!date^"+fmt.Sprintf("%d", time.Now().Unix())+"^{date_short_pretty} {time}|just now>", false, false))

	// Slack allows up to 10 fields per section block.
	if len(fields) > 10 {
		fields = fields[:10]
	}
	blocks = append(blocks, slack.NewSectionBlock(nil, fields, nil))

	// Details (rendered as native Slack mrkdwn so links/lists work).
	if d := strings.TrimSpace(info.Details); d != "" {
		body := markdownToSlackMrkdwn(d)
		// Slack section text is capped at 3000 chars.
		body = truncate(body, 2900)
		blocks = append(blocks, slack.NewSectionBlock(
			slack.NewTextBlockObject("mrkdwn", body, false, false),
			nil, nil))
	}

	// Optional runbook
	if rb := info.Meta["runbook_url"]; rb != "" {
		blocks = append(blocks, slack.NewContextBlock("",
			slack.NewTextBlockObject("mrkdwn", ":book: <"+rb+"|Runbook>", false, false)))
	}

	// Log entry (last status message)
	if info.LogEntry != "" {
		blocks = append(blocks, slack.NewContextBlock("",
			slack.NewTextBlockObject("plain_text", info.LogEntry, false, false)))
	}

	// Action buttons
	var actionBtns []slack.BlockElement
	switch info.State {
	case notification.AlertStateAcknowledged:
		actionBtns = []slack.BlockElement{
			slack.NewButtonBlockElement(alertCloseActionID, info.CallbackID,
				slack.NewTextBlockObject("plain_text", "Close", false, false)),
			slack.NewButtonBlockElement(alertEscalateActionID, info.CallbackID,
				slack.NewTextBlockObject("plain_text", "Escalate", false, false)),
		}
	case notification.AlertStateUnacknowledged:
		ackBtn := slack.NewButtonBlockElement(alertAckActionID, info.CallbackID,
			slack.NewTextBlockObject("plain_text", "Acknowledge", false, false))
		ackBtn.Style = slack.StylePrimary
		closeBtn := slack.NewButtonBlockElement(alertCloseActionID, info.CallbackID,
			slack.NewTextBlockObject("plain_text", "Close", false, false))
		closeBtn.Style = slack.StyleDanger
		actionBtns = []slack.BlockElement{
			ackBtn,
			closeBtn,
			slack.NewButtonBlockElement(alertEscalateActionID, info.CallbackID,
				slack.NewTextBlockObject("plain_text", "Escalate", false, false)),
		}
	}
	if len(actionBtns) > 0 && cfg.Slack.InteractiveMessages {
		blocks = append(blocks, slack.NewDividerBlock())
		blocks = append(blocks, slack.NewActionBlock(alertResponseBlockID, actionBtns...))
	}

	return slack.MsgOptionAttachments(
		slack.Attachment{
			Color:    color,
			Fallback: fmt.Sprintf("Alert #%d: %s", info.AlertID, slackutilsx.EscapeMessage(info.Summary)),
			Blocks:   slack.Blocks{BlockSet: blocks},
		},
	)
}

func chanTS(origChannelID, externalID string) (channelID, ts string) {
	ts = externalID
	if strings.Contains(ts, ":") {
		// DMs have a channel ID and timestamp separated by a colon,
		// so we need to split them out. Trying to update a message
		// with a user ID will fail.
		channelID, ts, _ = strings.Cut(ts, ":")
	} else {
		channelID = origChannelID
	}

	return channelID, ts
}

func (s *ChannelSender) SendMessage(ctx context.Context, msg notification.Message) (*notification.SentMessage, error) {
	cfg := config.FromContext(ctx)

	// Note: We don't use cfg.ApplicationName() here since that is configured in the Slack app as the bot name.

	var opts []slack.MsgOption
	var isUpdate bool
	var isFirstAlertPost bool           // tracks whether to record the alert thread on success
	var resolveThreadReply *alertThread // if non-nil, post a short reply in this thread after the main op
	var resolveByName string
	var trackAlertID int
	channelID := msg.DestArg(FieldSlackChannelID)
	if msg.DestType() == DestTypeSlackDirectMessage {
		// DMs are sent to the user ID, not the channel ID.
		channelID = msg.DestArg(FieldSlackUserID)
	}

	switch t := msg.(type) {
	case notification.Test:
		opts = append(opts, slack.MsgOptionText("This is a test message.", false))
	case notification.Verification:
		opts = append(opts, slack.MsgOptionText(fmt.Sprintf("Your verification code is: %s", t.Code), false))
	case notification.Alert:
		if t.OriginalStatus != nil {
			var ts string
			channelID, ts = chanTS(channelID, t.OriginalStatus.ProviderMessageID.ExternalID)

			// Reply in thread if we already sent a message for this alert.
			opts = append(opts,
				slack.MsgOptionTS(ts),
				slack.MsgOptionBroadcast(),
				slack.MsgOptionText(alertLink(ctx, t.AlertID, t.Summary), false),
			)
			break
		}

		// EP-vs-Service dedup: if this Alert is being sent to a Slack channel that
		// matches the service's notify-dest channel, skip the EP-action duplicate.
		// The service-level post (enqueued separately on alert create) is the source
		// of truth and will create the thread root.
		if msg.DestType() == DestTypeSlackChannel && t.ServiceID != "" {
			svcCh, err := s.serviceNotifyChannelArg(ctx, t.ServiceID)
			if err != nil {
				log.Log(ctx, fmt.Errorf("slack: service notify dest lookup: %w", err))
			} else if svcCh != "" && svcCh == channelID {
				// Already covered (or will be covered) by the service-level post.
				// Try to thread under it instead, otherwise drop silently.
				if th, _ := s.lookupAlertThread(ctx, t.AlertID); th != nil && th.ChannelID == channelID {
					log.Logf(log.WithFields(ctx, log.Fields{"AlertID": t.AlertID, "ChannelID": channelID}),
						"slack: EP action deduped against service notify dest; threading reply.")
					opts = append(opts,
						slack.MsgOptionTS(th.ThreadTS),
						slack.MsgOptionText("EP escalation: "+alertLink(ctx, t.AlertID, t.Summary), false),
					)
					break
				}
				// Thread not yet created — service-level post is still in-flight.
				// Do NOT dedup; let this EP notification go through so the alert
				// actually appears in the channel.
				log.Logf(log.WithFields(ctx, log.Fields{"AlertID": t.AlertID, "ChannelID": channelID}),
					"slack: service notify dest thread not found yet; posting normally.")
			}
		}

		isFirstAlertPost = true
		trackAlertID = t.AlertID
		opts = append(opts, alertMsgOptionRich(ctx, alertBlockInfo{
			CallbackID:  t.MsgID(),
			AlertID:     t.AlertID,
			Summary:     t.Summary,
			Details:     t.Details,
			ServiceName: t.ServiceName,
			LogEntry:    "Unacknowledged",
			State:       notification.AlertStateUnacknowledged,
			Meta:        t.Meta,
		}))
	case notification.AlertStatus:
		isUpdate = true
		var ts string
		channelID, ts = chanTS(channelID, t.OriginalStatus.ProviderMessageID.ExternalID)
		opts = append(opts,
			slack.MsgOptionUpdate(ts),
			alertMsgOptionRich(ctx, alertBlockInfo{
				CallbackID: t.OriginalStatus.ID,
				AlertID:    t.AlertID,
				Summary:    t.Summary,
				Details:    t.Details,
				LogEntry:   t.LogEntry,
				State:      t.NewAlertState,
			}),
		)
		// On resolve, schedule a short thread reply.
		if t.NewAlertState == notification.AlertStateClosed {
			resolveThreadReply = &alertThread{
				ChannelID: channelID,
				ThreadTS:  ts,
			}
			resolveByName = t.LogEntry
		}
	case notification.AlertBundle:
		opts = append(opts, slack.MsgOptionText(
			fmt.Sprintf("Service '%s' has %d unacknowledged alerts.\n\n<%s>", slackutilsx.EscapeMessage(t.ServiceName), t.Count, cfg.CallbackURL("/services/"+t.ServiceID+"/alerts")),
			false))
	case notification.SignalMessage:
		opts = append(opts, slack.MsgOptionText(t.Param("message"), false))
	case notification.ScheduleOnCallUsers:
		opts = append(opts, slack.MsgOptionText(s.onCallNotificationText(ctx, t), false))
	default:
		return nil, errors.Errorf("unsupported message type: %T", t)
	}

	var externalID string
	var postedTS string
	err := s.withClient(ctx, func(c *slack.Client) error {
		msgChan, msgTS, err := c.PostMessageContext(ctx, channelID, opts...)
		if err != nil {
			return err
		}
		postedTS = msgTS
		if msgChan != channelID {
			// DMs have a generated channel ID that we need to store
			// along with the timestamp that does not match the original
			// in order to update the message.
			externalID = fmt.Sprintf("%s:%s", msgChan, msgTS)
		} else {
			// For other channels, we can just store the timestamp,
			// to preserve compatibility with older versions of GoAlert.
			externalID = msgTS
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Persist alert -> thread mapping for first-time alert posts to a Slack
	// channel. This enables the Slack-thread contact method (DM-on-thread) to
	// reply in the alert thread later.
	if isFirstAlertPost && trackAlertID > 0 && msg.DestType() == DestTypeSlackChannel {
		teamID, _ := s.TeamID(ctx)
		if rerr := s.recordAlertThread(ctx, alertThread{
			AlertID:   trackAlertID,
			ChannelID: channelID,
			ThreadTS:  postedTS,
			TeamID:    teamID,
		}); rerr != nil {
			log.Log(log.WithFields(ctx, log.Fields{"AlertID": trackAlertID}),
				fmt.Errorf("slack: record alert thread: %w", rerr))
		} else {
			log.Logf(log.WithFields(ctx, log.Fields{
				"AlertID":   trackAlertID,
				"ChannelID": channelID,
				"ThreadTS":  postedTS,
			}), "slack: alert thread recorded.")
		}
	}

	// Optional: short "Resolved by ..." reply in the alert's thread.
	if resolveThreadReply != nil && resolveThreadReply.ThreadTS != "" {
		text := ":white_check_mark: " + resolveByName
		rerr := s.withClient(ctx, func(c *slack.Client) error {
			_, _, e := c.PostMessageContext(ctx, resolveThreadReply.ChannelID,
				slack.MsgOptionTS(resolveThreadReply.ThreadTS),
				slack.MsgOptionText(text, false),
			)
			return e
		})
		if rerr != nil {
			log.Log(ctx, fmt.Errorf("slack: resolve thread reply: %w", rerr))
		}
	}

	if isUpdate {
		externalID = ""
	}

	return &notification.SentMessage{
		ExternalID: externalID,
		State:      notification.StateDelivered,
	}, nil
}

func (s *ChannelSender) tokenInfo(ctx context.Context) (*slack.AuthTestResponse, error) {
	cfg := config.FromContext(ctx)

	s.teamMx.Lock()
	defer s.teamMx.Unlock()

	info, ok := s.botInfoCache.Get(cfg.Slack.AccessToken)
	if ok {
		return info, nil
	}

	var err error
	err = s.withClient(ctx, func(c *slack.Client) error {
		info, err = c.AuthTestContext(ctx)
		if err != nil {
			return err
		}

		s.botInfoCache.Add(cfg.Slack.AccessToken, info)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("lookup bot info: %w", err)
	}

	return info, nil
}

// BotName returns the bot name from Slack's auth.test API
func (s *ChannelSender) BotName(ctx context.Context) (string, error) {
	info, err := s.tokenInfo(ctx)
	if err != nil {
		return "", fmt.Errorf("lookup team ID for token: %w", err)
	}

	return info.User, nil
}
