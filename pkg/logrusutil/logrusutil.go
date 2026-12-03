/*
Copyright 2018 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package logrusutil implements some helpers for using logrus
package logrusutil

import (
	"bytes"
	"encoding/json"
	"maps"
	"sync"
	"time"

	"github.com/bombsimon/logrusr/v4"
	"github.com/sirupsen/logrus"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"sigs.k8s.io/prow/pkg/secretutil"
	"sigs.k8s.io/prow/pkg/version"
)

// DefaultFieldsFormatter wraps another logrus.Formatter, injecting
// DefaultFields into each Format() call, existing fields are preserved
// if they have the same key
type DefaultFieldsFormatter struct {
	WrappedFormatter logrus.Formatter
	DefaultFields    logrus.Fields
	PrintLineNumber  bool
}

var standardLoggerConfig struct {
	sync.Mutex
	censorer secretutil.Censorer
}

// InstallStandardLoggerCensorer enables censoring on the standard logger and
// preserves it across Init calls. Call it once during package initialization.
func InstallStandardLoggerCensorer(censorer secretutil.Censorer) {
	standardLoggerConfig.Lock()
	defer standardLoggerConfig.Unlock()
	standardLoggerConfig.censorer = censorer
	logrus.SetFormatter(NewFormatterWithCensor(logrus.StandardLogger().Formatter, censorer))
}

// Init set Logrus formatter
// if DefaultFieldsFormatter.wrappedFormatter is nil &logrus.JSONFormatter{} will be used instead
func Init(formatter *DefaultFieldsFormatter) {
	if formatter == nil {
		return
	}
	configured := *formatter
	if configured.WrappedFormatter == nil {
		configured.WrappedFormatter = &logrus.JSONFormatter{}
	}
	standardLoggerConfig.Lock()
	if censorer := standardLoggerConfig.censorer; censorer != nil {
		configured.WrappedFormatter = NewFormatterWithCensor(configured.WrappedFormatter, censorer)
	}
	logrus.SetFormatter(&configured)
	logrus.SetReportCaller(configured.PrintLineNumber)
	standardLoggerConfig.Unlock()

	// set the logger used by controller-runtime
	log.SetLogger(logrusr.New(logrus.StandardLogger()))
}

// ComponentInit is a syntax sugar for easier Init
func ComponentInit() {
	Init(
		&DefaultFieldsFormatter{
			PrintLineNumber: true,
			DefaultFields:   logrus.Fields{"component": version.Name},
		},
	)
}

// Format implements logrus.Formatter's Format. We allocate a new Fields
// map in order to not modify the caller's Entry, as that is not a thread
// safe operation.
func (f *DefaultFieldsFormatter) Format(entry *logrus.Entry) ([]byte, error) {
	data := make(logrus.Fields, len(entry.Data)+len(f.DefaultFields)+1)
	// GCP's log collection expects a "severity" field instead of "level"
	data["severity"] = entry.Level
	maps.Copy(data, f.DefaultFields)
	maps.Copy(data, entry.Data)
	return f.WrappedFormatter.Format(&logrus.Entry{
		Logger:  entry.Logger,
		Data:    data,
		Time:    entry.Time,
		Level:   entry.Level,
		Message: entry.Message,
		Caller:  entry.Caller,
	})
}

// CensoringFormatter represents a logrus formatter that
// can be used to censor sensitive information
type CensoringFormatter struct {
	delegate logrus.Formatter
	censorer secretutil.Censorer
}

func (f CensoringFormatter) Format(entry *logrus.Entry) ([]byte, error) {
	// Formatters can escape newlines and quotes, so censor strings before formatting.
	censoredEntry := *entry
	censoredEntry.Message = f.censorString(entry.Message)
	copiedFields := false
	for key, field := range entry.Data {
		value, ok := field.(string)
		if !ok {
			continue
		}
		censored := f.censorString(value)
		if censored == value {
			continue
		}
		if !copiedFields {
			censoredEntry.Data = maps.Clone(entry.Data)
			copiedFields = true
		}
		censoredEntry.Data[key] = censored
	}
	raw, err := f.delegate.Format(&censoredEntry)
	if err != nil {
		return raw, err
	}

	// The formatter can turn values such as errors into strings. Keep censoring
	// these, but preserve JSON keys and decode escaped values before censoring.
	censored := bytes.Clone(raw)
	f.censorer.Censor(&censored)
	if bytes.Equal(raw, censored) && bytes.IndexByte(raw, '\\') < 0 {
		return raw, nil
	}
	if !json.Valid(raw) {
		return censored, nil
	}
	return f.censorJSONStrings(raw), nil
}

func (f CensoringFormatter) censorString(value string) string {
	text := []byte(value)
	f.censorer.Censor(&text)
	return string(text)
}

func (f CensoringFormatter) censorJSONStrings(raw []byte) []byte {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var result []byte
	var lastOffset int
	for {
		start := int(decoder.InputOffset())
		token, err := decoder.Token()
		if err != nil {
			break // The caller has already validated the JSON.
		}
		value, ok := token.(string)
		if !ok {
			continue
		}
		end := int(decoder.InputOffset())
		if bytes.HasPrefix(bytes.TrimLeft(raw[end:], " \t\r\n"), []byte(":")) {
			continue // This token is an object key.
		}
		if censored := f.censorString(value); censored != value {
			// The previous token's offset may precede a comma or colon.
			start += bytes.IndexByte(raw[start:end], '"')
			encoded, _ := json.Marshal(censored) // Marshaling a string cannot fail.
			result = append(result, raw[lastOffset:start]...)
			result = append(result, encoded...)
			lastOffset = end
		}
	}
	if lastOffset == 0 {
		return raw
	}
	return append(result, raw[lastOffset:]...)
}

// NewCensoringFormatter generates a `CensoringFormatter` with
// a formatter as delegate and a set of strings to censor
func NewCensoringFormatter(f logrus.Formatter, getSecrets func() sets.Set[string]) CensoringFormatter {
	censorer := secretutil.NewCensorer()
	censorer.Refresh(sets.List(getSecrets())...)
	return NewFormatterWithCensor(f, censorer)
}

// NewFormatterWithCensor generates a `CensoringFormatter` with
// a formatter as delegate and censorer to use
func NewFormatterWithCensor(f logrus.Formatter, censorer secretutil.Censorer) CensoringFormatter {
	return CensoringFormatter{
		censorer: censorer,
		delegate: f,
	}
}

// ThrottledWarnf prints a warning the first time called and if at most `period` has elapsed since the last time.
func ThrottledWarnf(last *time.Time, period time.Duration, format string, args ...any) {
	if throttleCheck(last, period) {
		logrus.Warnf(format, args...)
	}
}

var throttleLock sync.RWMutex // Rare updates and concurrent readers, so reuse the same lock

// throttleCheck returns true when first called or if
// at least `period` has elapsed since the last time it returned true.
func throttleCheck(last *time.Time, period time.Duration) bool {
	// has it been at least `period` since we won the race?
	throttleLock.RLock()
	fresh := time.Since(*last) <= period
	throttleLock.RUnlock()
	if fresh { // event occurred too recently
		return false
	}
	// Event is stale, will we win the race?
	throttleLock.Lock()
	defer throttleLock.Unlock()
	now := time.Now()             // Recalculate now, we might wait awhile for the lock
	if now.Sub(*last) <= period { // Nope, we lost
		return false
	}
	*last = now
	return true
}
