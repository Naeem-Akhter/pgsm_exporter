package pgstatmonitorreceiver

import (
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/collector/config/configopaque"
	"go.opentelemetry.io/collector/scraper/scraperhelper"
)

// Config is the receiver's configuration.
type Config struct {
	scraperhelper.ControllerConfig `mapstructure:",squash"`

	// DSN is the libpq connection string or URL, e.g.
	// postgres://pgsm_exporter@db:5432/postgres. Opaque, so it is never
	// logged; use ${env:PGSM_DSN} to keep the password out of the file.
	DSN configopaque.String `mapstructure:"dsn"`

	// TopN bounds the queries with series of their own.
	TopN int `mapstructure:"top_n"`
	// HistogramTopN bounds the queries with a latency histogram.
	HistogramTopN int `mapstructure:"histogram_top_n"`
	// IdleTimeout forgets queries with no activity for this long.
	IdleTimeout time.Duration `mapstructure:"idle_timeout"`
	// RankHalfLife makes the top-N follow recent load; 0 ranks by total
	// time since tracking started.
	RankHalfLife time.Duration `mapstructure:"rank_half_life"`

	_ struct{}
}

func createDefaultConfig() *Config {
	cc := scraperhelper.NewDefaultControllerConfig()
	// pg_stat_monitor keeps 10 one-minute buckets by default; read well
	// within that.
	cc.CollectionInterval = 30 * time.Second
	return &Config{
		ControllerConfig: cc,
		TopN:             50,
		HistogramTopN:    20,
		IdleTimeout:      time.Hour,
		RankHalfLife:     15 * time.Minute,
	}
}

// Validate checks the configuration when the Collector loads it.
func (c *Config) Validate() error {
	var errs []error
	if c.DSN == "" {
		errs = append(errs, errors.New("dsn must be set"))
	} else if _, err := pgx.ParseConfig(string(c.DSN)); err != nil {
		// pgx's message does not repeat the DSN, so no password leaks.
		errs = append(errs, errors.New("dsn is not a valid connection string"))
	}
	if c.TopN < 1 {
		errs = append(errs, errors.New("top_n must be at least 1"))
	} else if c.HistogramTopN < 0 || c.HistogramTopN > c.TopN {
		errs = append(errs, errors.New("histogram_top_n must be between 0 and top_n"))
	}
	if c.IdleTimeout <= 0 {
		errs = append(errs, errors.New("idle_timeout must be positive"))
	}
	if c.RankHalfLife < 0 {
		errs = append(errs, errors.New("rank_half_life must not be negative"))
	}
	return errors.Join(errs...)
}
