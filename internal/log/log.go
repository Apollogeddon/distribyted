package log

import (
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/Apollogeddon/distribyted/internal/config"
	"github.com/mattn/go-colorable"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"gopkg.in/natefinch/lumberjack.v2"
)

const (
	FileName = "distribyted.log"

	// Standard log field keys
	KeyPath      = "path"
	KeyHash      = "hash"
	KeyComponent = "component"
	KeyRoute     = "route"
	KeyHost      = "host"
	KeyFile      = "file"
	KeyOp        = "op"
	KeyName      = "name"
)

// Logger returns a new logger with the specified component name attached.
func Logger(component string) zerolog.Logger {
	return log.With().Str(KeyComponent, component).Logger()
}

func Load(config *config.Log) {
	var writers []io.Writer

	// fix console colors on windows
	cso := colorable.NewColorableStdout()

	writers = append(writers, zerolog.ConsoleWriter{Out: cso, TimeFormat: time.DateTime})
	if w := newRollingFile(config); w != nil {
		writers = append(writers, w)
	}
	mw := io.MultiWriter(writers...)

	log.Logger = log.Output(mw)
	zerolog.TimeFieldFormat = zerolog.TimeFormatUnix

	SetDebug(config.Debug)
}

// SetDebug has everything logged, or only what's usual.
func SetDebug(on bool) {
	l := zerolog.InfoLevel
	if on {
		l = zerolog.DebugLevel
	}
	zerolog.SetGlobalLevel(l)
}

func newRollingFile(config *config.Log) io.Writer {
	if config == nil {
		return nil
	}
	if err := os.MkdirAll(config.Path, 0o750); err != nil {
		log.Error().Err(err).Str("path", config.Path).Msg("can't create log directory")
		return nil
	}

	return &lumberjack.Logger{
		Filename:   filepath.Join(config.Path, FileName),
		MaxBackups: config.MaxBackups, // files
		MaxSize:    config.MaxSize,    // megabytes
		MaxAge:     config.MaxAge,     // days
	}
}
