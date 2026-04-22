package slack

import (
	"database/sql"
	"net/http"

	"github.com/target/goalert/user"
)

// Config contains values used for the Slack notification sender.
type Config struct {
	BaseURL   string
	UserStore *user.Store
	Client    *http.Client

	// DB is used to persist alert thread metadata and to support service-level
	// channel deduplication. It may be nil; in that case thread tracking and
	// dedup features are disabled.
	DB *sql.DB
}
