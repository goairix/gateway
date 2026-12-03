package logger

import (
	"context"
	"io"
	"os"
	"time"

	rotateLogs "github.com/lestrrat-go/file-rotatelogs"
	"go.opentelemetry.io/contrib/bridges/otelzap"
	otellog "go.opentelemetry.io/otel/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/goairix/gateway/config"
)

const logFileExt = ".log"

func newZapLogger(debug bool, level zapcore.Level, provider otellog.LoggerProvider) (*logger, io.Closer, error) {
	zapEncoderConfig := zapcore.EncoderConfig{
		MessageKey:   "msg",                       // 结构化（json）输出：msg的key
		LevelKey:     "level",                     // 结构化（json）输出：日志级别的key（INFO，WARN，ERROR等）
		TimeKey:      "ts",                        // 结构化（json）输出：时间的key（INFO，WARN，ERROR等）
		CallerKey:    "file",                      // 结构化（json）输出：打印日志的文件对应的Key
		EncodeLevel:  zapcore.CapitalLevelEncoder, // 将日志级别转换成大写（INFO，WARN，ERROR等）
		EncodeCaller: zapcore.FullCallerEncoder,
		EncodeTime: func(t time.Time, enc zapcore.PrimitiveArrayEncoder) { // 输出的时间格式
			enc.AppendString(t.Format(time.DateTime))
		},
		EncodeDuration: func(d time.Duration, enc zapcore.PrimitiveArrayEncoder) {
			enc.AppendInt64(int64(d) / 1000000)
		},
	}

	fileWriter, err := logFileWriter()
	if err != nil {
		return nil, nil, err
	}
	output := zapcore.AddSync(fileWriter)
	if debug {
		output = zapcore.NewMultiWriteSyncer(zapcore.AddSync(os.Stdout), output)
	}
	core := zapcore.NewCore(zapcore.NewJSONEncoder(zapEncoderConfig), output, level)
	opts := []zap.Option{zap.AddCaller(), zap.AddStacktrace(zap.WarnLevel)}
	if provider != nil {
		remote := otelzap.NewCore(scope, otelzap.WithLoggerProvider(provider))
		core = zapcore.NewTee(core, remote)
		opts = append(opts, zap.IncreaseLevel(level))
	}
	if flusher, ok := provider.(interface{ ForceFlush(context.Context) error }); ok {
		// Fatal exits and an unrecovered panic skips the provider's shutdown.
		opts = append(opts, zap.Hooks(func(entry zapcore.Entry) error {
			if entry.Level < zapcore.PanicLevel {
				return nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return flusher.ForceFlush(ctx)
		}))
	}
	raw := zap.New(core, opts...)
	return &logger{raw: raw, caller: raw.WithOptions(zap.AddCallerSkip(2)), export: provider != nil}, fileWriter, nil
}

func logFileWriter() (io.WriteCloser, error) {
	filename := config.LogPath + "/gateway"
	return rotateLogs.New(
		filename+".%Y-%m-%d"+logFileExt,
		rotateLogs.WithLinkName(filename+logFileExt),
		rotateLogs.WithMaxAge(time.Hour*24*30),    // 保存30天
		rotateLogs.WithRotationTime(time.Hour*24), // 切割频率 24小时
	)
}
