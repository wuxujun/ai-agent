package askpipeline

import (
	"time"

	"github.com/wuxujun/ai-agent/internal/config"
)

type Options struct {
	MaxRounds        int
	MinCoverage      float64
	PerSourceTopK    int
	FinalTopK        int
	SourceTimeout    time.Duration
	MaxEvidenceBytes int
}

func OptionsFromConfig(cfg config.AskConfig) Options {
	return Options{
		MaxRounds:        cfg.MaxRounds,
		MinCoverage:      cfg.MinCoverage,
		PerSourceTopK:    cfg.PerSourceTopK,
		FinalTopK:        cfg.FinalTopK,
		SourceTimeout:    time.Duration(cfg.SourceTimeoutSeconds) * time.Second,
		MaxEvidenceBytes: cfg.MaxEvidenceBytes,
	}.normalized()
}

func (o Options) normalized() Options {
	if o.MaxRounds <= 0 {
		o.MaxRounds = 2
	}
	if o.MaxRounds > 3 {
		o.MaxRounds = 3
	}
	if o.MinCoverage <= 0 || o.MinCoverage > 1 {
		o.MinCoverage = 0.7
	}
	if o.PerSourceTopK <= 0 {
		o.PerSourceTopK = 5
	}
	if o.PerSourceTopK > 20 {
		o.PerSourceTopK = 20
	}
	if o.FinalTopK <= 0 {
		o.FinalTopK = 8
	}
	if o.FinalTopK > 20 {
		o.FinalTopK = 20
	}
	if o.SourceTimeout <= 0 {
		o.SourceTimeout = 8 * time.Second
	}
	if o.MaxEvidenceBytes < 2000 {
		o.MaxEvidenceBytes = 24000
	}
	return o
}
