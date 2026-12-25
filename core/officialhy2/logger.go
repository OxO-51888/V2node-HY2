package officialhy2

import (
	"fmt"
	"net"
	"strings"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

type eventLogger struct {
	logger *zap.Logger
}

func (l *eventLogger) Connect(addr net.Addr, _ string, tx uint64) {
	l.logger.Info("client connected", zap.String("addr", addr.String()), zap.Uint64("tx", tx))
}

func (l *eventLogger) Disconnect(addr net.Addr, _ string, err error) {
	l.logger.Info("client disconnected", zap.String("addr", addr.String()), zap.Error(err))
}

func (l *eventLogger) TCPRequest(addr net.Addr, _ string, reqAddr string) {
	if ce := l.logger.Check(zap.DebugLevel, "TCP request"); ce != nil {
		ce.Write(zap.String("addr", addr.String()), zap.String("reqAddr", reqAddr))
	}
}

func (l *eventLogger) TCPError(addr net.Addr, _ string, reqAddr string, err error) {
	if err == nil {
		if ce := l.logger.Check(zap.DebugLevel, "TCP closed"); ce != nil {
			ce.Write(zap.String("addr", addr.String()), zap.String("reqAddr", reqAddr))
		}
		return
	}
	if ce := l.logger.Check(zap.DebugLevel, "TCP error"); ce != nil {
		ce.Write(zap.String("addr", addr.String()), zap.String("reqAddr", reqAddr), zap.Error(err))
	}
}

func (l *eventLogger) UDPRequest(addr net.Addr, _ string, sessionID uint32, reqAddr string) {
	if ce := l.logger.Check(zap.DebugLevel, "UDP request"); ce != nil {
		ce.Write(zap.String("addr", addr.String()), zap.Uint32("sessionId", sessionID), zap.String("reqAddr", reqAddr))
	}
}

func (l *eventLogger) UDPError(addr net.Addr, _ string, sessionID uint32, err error) {
	if err == nil {
		if ce := l.logger.Check(zap.DebugLevel, "UDP closed"); ce != nil {
			ce.Write(zap.String("addr", addr.String()), zap.Uint32("sessionId", sessionID))
		}
		return
	}
	if ce := l.logger.Check(zap.DebugLevel, "UDP error"); ce != nil {
		ce.Write(zap.String("addr", addr.String()), zap.Uint32("sessionId", sessionID), zap.Error(err))
	}
}

func newLogger(level string) (*zap.Logger, error) {
	zapLevel, ok := map[string]zapcore.Level{
		"debug": zapcore.DebugLevel,
		"info":  zapcore.InfoLevel,
		"warn":  zapcore.WarnLevel,
		"error": zapcore.ErrorLevel,
	}[strings.ToLower(level)]
	if !ok {
		return nil, fmt.Errorf("unsupported log level: %s", level)
	}
	return zap.Config{
		Level:             zap.NewAtomicLevelAt(zapLevel),
		DisableCaller:     true,
		DisableStacktrace: true,
		Encoding:          "console",
		EncoderConfig: zapcore.EncoderConfig{
			TimeKey:        "time",
			LevelKey:       "level",
			NameKey:        "logger",
			MessageKey:     "msg",
			LineEnding:     zapcore.DefaultLineEnding,
			EncodeLevel:    zapcore.CapitalColorLevelEncoder,
			EncodeTime:     zapcore.RFC3339TimeEncoder,
			EncodeDuration: zapcore.SecondsDurationEncoder,
		},
		OutputPaths:      []string{"stderr"},
		ErrorOutputPaths: []string{"stderr"},
	}.Build()
}
