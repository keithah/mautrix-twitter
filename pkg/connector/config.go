package connector

import (
	_ "embed"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
	"strings"
	"text/template"

	up "go.mau.fi/util/configupgrade"
	"gopkg.in/yaml.v3"
	"maunium.net/go/mautrix/event"
)

//go:embed example-config.yaml
var ExampleConfig string

type Config struct {
	DisplaynameTemplate   string `yaml:"displayname_template"`
	ConversationSyncLimit int    `yaml:"conversation_sync_limit"`
	CacheSession          bool   `yaml:"cache_session"`

	X bool `yaml:"x"`

	PinnedTag  event.RoomTag `yaml:"pinned_tag"`
	ArchiveTag event.RoomTag `yaml:"archive_tag"`

	LogRedactedLoginResponses bool `yaml:"log_redacted_login_responses"`

	// Feed mirrors the login's chronological home timeline into a dedicated
	// room (see pkg/feed). Disabled unless enabled=true.
	Feed FeedConfig `yaml:"feed"`

	displaynameTemplate *template.Template `yaml:"-"`
}

// FeedConfig configures home-timeline mirroring. All feed behaviour that
// varies per room (blocked users, poll cadence) lives in portal metadata;
// this section only holds deployment-wide settings.
type FeedConfig struct {
	Enabled bool `yaml:"enabled"`
	// HomeLatestTimelineQueryID is the GraphQL operation id for
	// HomeLatestTimeline. X rotates these; override here when fetches fail.
	// Empty falls back to the built-in default.
	HomeLatestTimelineQueryID string `yaml:"home_latest_timeline_query_id"`
	// HomeTimelineQueryID is the GraphQL operation id for the
	// algorithmic HomeTimeline ("For You") feed. X rotates these;
	// override here when fetches fail. Empty falls back to the
	// built-in default.
	HomeTimelineQueryID string `yaml:"home_timeline_query_id"`
	// PollIntervalSecs is the default poll cadence (0 = 120s).
	PollIntervalSecs int `yaml:"poll_interval_secs"`
	// Write-back operation ids (CreateTweet/Favorite/Unfavorite),
	// verified live 2026-12-13. Empty falls back to the built-in
	// defaults in pkg/twittermeow.
	CreateTweetQueryID     string `yaml:"create_tweet_query_id"`
	FavoriteTweetQueryID   string `yaml:"favorite_tweet_query_id"`
	UnfavoriteTweetQueryID string `yaml:"unfavorite_tweet_query_id"`
}

// DefaultHomeLatestTimelineQueryID is the built-in fallback operation id.
const DefaultHomeLatestTimelineQueryID = "IVA5BUbeYPTrpYekQH7jiA"

func (c *FeedConfig) QueryID() string {
	if c != nil && c.HomeLatestTimelineQueryID != "" {
		return c.HomeLatestTimelineQueryID
	}
	return DefaultHomeLatestTimelineQueryID
}

// ForYouQueryID returns the configured HomeTimeline query id.
func (c *FeedConfig) ForYouQueryID() string {
	if c != nil && c.HomeTimelineQueryID != "" {
		return c.HomeTimelineQueryID
	}
	return twittermeow.DefaultHomeTimelineQueryID
}

type umConfig Config

func (c *Config) UnmarshalYAML(node *yaml.Node) error {
	err := node.Decode((*umConfig)(c))
	if err != nil {
		return err
	}
	return c.PostProcess()
}

func (c *Config) PostProcess() error {
	var err error
	c.displaynameTemplate, err = template.New("displayname").Parse(c.DisplaynameTemplate)
	return err
}

func upgradeConfig(helper up.Helper) {
	helper.Copy(up.Str, "displayname_template")
	helper.Copy(up.Int, "conversation_sync_limit")
	helper.Copy(up.Bool, "cache_session")
	helper.Copy(up.Bool, "x")
	helper.Copy(up.Str|up.Null, "pinned_tag")
	helper.Copy(up.Str|up.Null, "archive_tag")
	helper.Copy(up.Bool, "log_redacted_login_responses")
	helper.Copy(up.Bool, "feed", "enabled")
	helper.Copy(up.Str, "feed", "home_latest_timeline_query_id")
	helper.Copy(up.Str, "feed", "home_timeline_query_id")
	helper.Copy(up.Int, "feed", "poll_interval_secs")
	helper.Copy(up.Str, "feed", "create_tweet_query_id")
	helper.Copy(up.Str, "feed", "favorite_tweet_query_id")
	helper.Copy(up.Str, "feed", "unfavorite_tweet_query_id")
}

type DisplaynameParams struct {
	Username    string
	DisplayName string
}

func (c *Config) FormatDisplayname(username string, displayname string) string {
	var nameBuf strings.Builder
	err := c.displaynameTemplate.Execute(&nameBuf, &DisplaynameParams{
		Username:    username,
		DisplayName: displayname,
	})
	if err != nil {
		panic(err)
	}
	return nameBuf.String()
}

func (tc *TwitterConnector) GetConfig() (string, any, up.Upgrader) {
	return ExampleConfig, &tc.Config, &up.StructUpgrader{
		SimpleUpgrader: up.SimpleUpgrader(upgradeConfig),
		Base:           ExampleConfig,
	}
}
