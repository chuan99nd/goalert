package slack

import (
	"context"
	"errors"
	"fmt"

	"github.com/slack-go/slack"
	"github.com/target/goalert/config"
	"github.com/target/goalert/gadb"
	"github.com/target/goalert/notification"
	"github.com/target/goalert/notification/nfydest"
	"github.com/target/goalert/permission"
	"github.com/target/goalert/util/log"
	"github.com/target/goalert/validation"
)

// DestTypeSlackThread is the destination type for the Slack-thread contact
// method. When an on-call user with this CM is reached for an alert, GoAlert
// posts a tagged reply in the alert's Slack thread (created by the
// service-level Slack channel). If the alert has no thread (for example, the
// service has no notify-dest configured), the message is sent as a Slack DM
// to the user as a fallback.
const (
	DestTypeSlackThread = "builtin-slack-thread"

	// FieldSlackUserIDOpt is the optional Slack user ID to tag. If empty, the
	// sender will attempt to resolve the user's Slack ID by their email
	// address via users.lookupByEmail.
	FieldSlackUserIDOpt = "slack_user_id"
)

// NewSlackThreadDest constructs a Slack-thread destination from an optional
// Slack user ID. The userID may be empty.
func NewSlackThreadDest(userID string) gadb.DestV1 {
	return gadb.NewDestV1(DestTypeSlackThread, FieldSlackUserIDOpt, userID)
}

// ThreadSender posts tagged replies in alert Slack threads. It wraps the
// existing ChannelSender to share the slack client + caches.
type ThreadSender struct {
	*ChannelSender
}

// ThreadSender returns a ThreadSender wrapping this ChannelSender.
func (s *ChannelSender) ThreadSender() *ThreadSender { return &ThreadSender{s} }

var (
	_ nfydest.Provider      = (*ThreadSender)(nil)
	_ nfydest.MessageSender = (*ThreadSender)(nil)
)

func (ts *ThreadSender) ID() string { return DestTypeSlackThread }

func (ts *ThreadSender) TypeInfo(ctx context.Context) (*nfydest.TypeInfo, error) {
	cfg := config.FromContext(ctx)
	return &nfydest.TypeInfo{
		Type:                       DestTypeSlackThread,
		Name:                       "Slack Thread Reply",
		Enabled:                    cfg.Slack.Enable,
		SupportsAlertNotifications: true,
		SupportsUserVerification:   true,
		// Skip verification: we can't easily round-trip a thread message back
		// to a verification code. The user's Slack ID is either supplied or
		// resolved by email at send time.
		UserVerificationRequired: false,
		StatusUpdatesRequired:    false,
		SupportsStatusUpdates:    false,
		RequiredFields: []nfydest.FieldConfig{{
			FieldID:         FieldSlackUserIDOpt,
			Label:           "Slack User ID (optional)",
			PlaceholderText: "Uxxxxxxxx",
			InputType:       "text",
			Hint:            "If left empty, GoAlert will look up the Slack user by your account email.",
		}},
	}, nil
}

func (ts *ThreadSender) ValidateField(ctx context.Context, fieldID, value string) error {
	switch fieldID {
	case FieldSlackUserIDOpt:
		if value == "" {
			return nil // empty = auto-infer
		}
		return ts.ValidateUser(ctx, value)
	}
	return validation.NewGenericError("unknown field ID")
}

func (ts *ThreadSender) DisplayInfo(ctx context.Context, args map[string]string) (*nfydest.DisplayInfo, error) {
	if args == nil {
		args = make(map[string]string)
	}
	uid := args[FieldSlackUserIDOpt]
	if uid == "" {
		return &nfydest.DisplayInfo{
			IconURL:     "builtin://slack",
			IconAltText: "Slack",
			Text:        "Slack thread (auto-resolve by email)",
		}, nil
	}
	u, err := ts.User(ctx, uid)
	if err != nil {
		// Fall back to a generic display so a stale/invalid ID doesn't break
		// the UI.
		return &nfydest.DisplayInfo{
			IconURL:     "builtin://slack",
			IconAltText: "Slack",
			Text:        "Slack thread (" + uid + ")",
		}, nil
	}
	return &nfydest.DisplayInfo{
		IconURL:     "builtin://slack",
		IconAltText: "Slack",
		Text:        "Slack thread (@" + u.Name + ")",
	}, nil
}

// resolveSlackUserID returns the Slack user ID to tag for the given GoAlert
// user. If the destination explicitly carries a Slack user ID, that is used;
// otherwise the GoAlert user's email is looked up via users.lookupByEmail.
//
// Returns "" with no error when no ID can be resolved (caller should log and
// degrade gracefully).
func (ts *ThreadSender) resolveSlackUserID(ctx context.Context, dest gadb.DestV1, goalertUserID string) (string, error) {
	if id := dest.Arg(FieldSlackUserIDOpt); id != "" {
		return id, nil
	}
	if ts.cfg.UserStore == nil || goalertUserID == "" {
		return "", nil
	}
	// Need an authorised context to read the user's email.
	uctx := permission.SystemContext(ctx, "SlackThreadResolve")
	u, err := ts.cfg.UserStore.FindOne(uctx, goalertUserID)
	if err != nil {
		return "", fmt.Errorf("lookup goalert user: %w", err)
	}
	if u.Email == "" {
		return "", nil
	}

	// Cached lookup: re-use userInfoCache by indexing under "email:<addr>".
	cacheKey := "email:" + u.Email
	if cached, ok := ts.userInfoCache.Get(cacheKey); ok && cached != nil {
		return cached.ID, nil
	}

	var slackUser *slack.User
	err = ts.withClient(ctx, func(c *slack.Client) error {
		su, e := c.GetUserByEmailContext(ctx, u.Email)
		if e != nil {
			return e
		}
		slackUser = su
		return nil
	})
	if err != nil {
		// Don't surface as an error - just log and degrade.
		log.Log(log.WithFields(ctx, log.Fields{
			"GoAlertUserID": goalertUserID,
			"Email":         u.Email,
		}), fmt.Errorf("slack: lookup by email failed: %w", err))
		return "", nil
	}
	if slackUser == nil {
		return "", nil
	}
	ts.userInfoCache.Add(cacheKey, slackUser)
	return slackUser.ID, nil
}

// SendMessage posts a tagged reply in the alert's Slack thread (or sends a
// Slack DM as a fallback when no thread is known).
func (ts *ThreadSender) SendMessage(ctx context.Context, msg notification.Message) (*notification.SentMessage, error) {
	cfg := config.FromContext(ctx)
	if !cfg.Slack.Enable {
		return nil, errors.New("slack is not enabled")
	}

	switch t := msg.(type) {
	case notification.Test:
		return ts.sendThreadFallbackDM(ctx, msg, "GoAlert: this is a test message.")
	case notification.Verification:
		return ts.sendThreadFallbackDM(ctx, msg, fmt.Sprintf("GoAlert verification code: %s", t.Code))
	case notification.Alert:
		return ts.sendAlertThreadReply(ctx, t)
	case notification.AlertStatus:
		// Status updates not supported on this CM; succeed silently.
		return &notification.SentMessage{State: notification.StateDelivered, StateDetails: "status updates skipped"}, nil
	}
	return nil, fmt.Errorf("unsupported message type: %T", msg)
}

func (ts *ThreadSender) sendAlertThreadReply(ctx context.Context, t notification.Alert) (*notification.SentMessage, error) {
	// Resolve Slack user ID to tag. Best-effort.
	slackUserID, err := ts.resolveSlackUserID(ctx, t.Dest, permission.UserID(ctx))
	if err != nil {
		log.Log(ctx, err)
	}

	mention := ""
	if slackUserID != "" {
		mention = fmt.Sprintf("<@%s> ", slackUserID)
	}
	text := fmt.Sprintf("%syou are on-call for %s", mention, alertLink(ctx, t.AlertID, t.Summary))

	thr, err := ts.lookupAlertThread(ctx, t.AlertID)
	if err != nil {
		log.Log(ctx, fmt.Errorf("slack: lookup alert thread: %w", err))
	}

	logCtx := log.WithFields(ctx, log.Fields{
		"AlertID":     t.AlertID,
		"SlackUserID": slackUserID,
	})

	if thr != nil && thr.ThreadTS != "" {
		var externalID string
		err = ts.withClient(ctx, func(c *slack.Client) error {
			ch, ts2, e := c.PostMessageContext(ctx, thr.ChannelID,
				slack.MsgOptionTS(thr.ThreadTS),
				slack.MsgOptionText(text, false),
			)
			if e != nil {
				return e
			}
			externalID = fmt.Sprintf("%s:%s", ch, ts2)
			return nil
		})
		if err != nil {
			return nil, err
		}
		log.Logf(logCtx, "slack: thread reply posted.")
		return &notification.SentMessage{ExternalID: externalID, State: notification.StateDelivered}, nil
	}

	// Fallback: send DM directly to the resolved Slack user (if any).
	if slackUserID == "" {
		log.Logf(logCtx, "slack: no thread + no resolved slack user; dropping (alert will still be delivered via other CMs).")
		return &notification.SentMessage{State: notification.StateFailedTemp, StateDetails: "no slack user resolved and no alert thread"}, nil
	}
	log.Logf(logCtx, "slack: no thread for alert; sending DM fallback.")
	var externalID string
	err = ts.withClient(ctx, func(c *slack.Client) error {
		ch, ts2, e := c.PostMessageContext(ctx, slackUserID,
			alertMsgOptionRich(ctx, alertBlockInfo{
				CallbackID:  t.MsgID(),
				AlertID:     t.AlertID,
				Summary:     t.Summary,
				Details:     t.Details,
				ServiceName: t.ServiceName,
				LogEntry:    "Unacknowledged (DM fallback)",
				State:       notification.AlertStateUnacknowledged,
				Meta:        t.Meta,
			}),
		)
		if e != nil {
			return e
		}
		externalID = fmt.Sprintf("%s:%s", ch, ts2)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &notification.SentMessage{ExternalID: externalID, State: notification.StateDelivered}, nil
}

func (ts *ThreadSender) sendThreadFallbackDM(ctx context.Context, msg notification.Message, text string) (*notification.SentMessage, error) {
	slackUserID, err := ts.resolveSlackUserID(ctx, gadb.DestV1{
		Type: DestTypeSlackThread,
		Args: map[string]string{FieldSlackUserIDOpt: msg.DestArg(FieldSlackUserIDOpt)},
	}, permission.UserID(ctx))
	if err != nil {
		log.Log(ctx, err)
	}
	if slackUserID == "" {
		return &notification.SentMessage{State: notification.StateFailedTemp, StateDetails: "no slack user resolved"}, nil
	}
	var externalID string
	err = ts.withClient(ctx, func(c *slack.Client) error {
		ch, ts2, e := c.PostMessageContext(ctx, slackUserID, slack.MsgOptionText(text, false))
		if e != nil {
			return e
		}
		externalID = fmt.Sprintf("%s:%s", ch, ts2)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &notification.SentMessage{ExternalID: externalID, State: notification.StateDelivered}, nil
}

// userIDFromMessage was removed; resolveSlackUserID now reads the goalert
// user ID directly from the request context via permission.UserID(ctx).
