package library

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"unicode/utf16"

	"margin/internal/domain"
)

func markerEngine(t *testing.T, preflight bool) domain.Engine {
	t.Helper()
	e := &validatingEngine{}
	e.validate = func(_ context.Context, text, _ string) error {
		if text == "[...]" {
			return domain.ErrNoSpeech
		}
		return nil
	}
	e.set(func(_ context.Context, text, _ string, _ float64) ([]float32, int, error) {
		if text == "[...]" {
			if preflight {
				t.Error("preflight no-speech passage reached synthesis")
			}
			return nil, 0, domain.ErrNoSpeech
		}
		samples := make([]float32, 2400)
		for i := range samples {
			samples[i] = .1
		}
		return samples, 24000, nil
	})
	if preflight {
		return e
	}
	return &e.fakeEngine
}

func TestNoSpeechPassagesDoNotProduceAudioOrCaptions(t *testing.T) {
	for _, preflight := range []bool{true, false} {
		t.Run(map[bool]string{true: "preflight", false: "synthesis"}[preflight], func(t *testing.T) {
			app, err := New(Options{DataDir: t.TempDir(), Engine: markerEngine(t, preflight)})
			if err != nil {
				t.Fatal(err)
			}
			defer app.Close()
			text := "[...]\n\nFirst sentence. [...]\n\n" + strings.Repeat("[...]\n\n", 25) + "Second sentence.\n\n[...]"
			item, err := app.Create(map[string]any{"text": text, "speed": 1.0})
			if err != nil {
				t.Fatal(err)
			}
			app.Start(context.Background())
			done := awaitStatus(t, app, item.ID, "complete")
			if len(done.Cues) != 2 || done.Cues[0].Text != "First sentence." || done.Cues[1].Text != "Second sentence." {
				t.Fatalf("no-speech passages leaked into captions: %+v", done.Cues)
			}
			if done.Cues[0].Start != 0 || done.Cues[1].Start != .55 || done.Duration != 1.1 {
				t.Fatalf("markers added silence or lost a paragraph pause: cues=%+v, duration=%v", done.Cues, done.Duration)
			}
			if done.Text != item.Text {
				t.Fatal("original text was changed")
			}
		})
	}
}

func TestOnlyNoSpeechPassagesLeaveNoEmptyRecording(t *testing.T) {
	for _, preflight := range []bool{true, false} {
		t.Run(map[bool]string{true: "preflight", false: "synthesis"}[preflight], func(t *testing.T) {
			app, err := New(Options{DataDir: t.TempDir(), Engine: markerEngine(t, preflight)})
			if err != nil {
				t.Fatal(err)
			}
			defer app.Close()
			item := createTest(t, app, "[...]\n\n[...]\n\n[...]")
			app.Start(context.Background())
			done := awaitStatus(t, app, item.ID, "failed")
			if done.Error == nil || *done.Error != domain.ErrNoSpeech.Error() || len(done.Cues) != 0 || done.Duration != 0 {
				t.Fatalf("unexpected no-speech result: %+v", done)
			}
			folder, _ := app.Path(item.ID)
			files, err := os.ReadDir(folder)
			if err != nil || len(files) != 0 {
				t.Fatalf("empty recording artifacts left behind: %v, %v", files, err)
			}
		})
	}
}

func TestFailureLocationPersistsAndClearsOnRetry(t *testing.T) {
	for _, preflight := range []bool{true, false} {
		t.Run(map[bool]string{true: "preflight", false: "synthesis"}[preflight], func(t *testing.T) {
			root := t.TempDir()
			engine := &validatingEngine{}
			seen := 0
			failure := errors.New("The passage could not be read.")
			check := func(text string) error {
				if text == "Repeated sentence." {
					seen++
					if seen == 2 {
						return failure
					}
				}
				return nil
			}
			engine.validate = func(_ context.Context, text, _ string) error { return check(text) }
			engine.set(func(_ context.Context, text, _ string, _ float64) ([]float32, int, error) {
				if preflight {
					t.Error("failed preflight allowed synthesis")
				}
				return []float32{.1, .2}, 24000, check(text)
			})
			var speech domain.Engine = &engine.fakeEngine
			if preflight {
				speech = engine
			}
			app, err := New(Options{DataDir: root, Engine: speech})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { app.Close() })
			item := createTest(t, app, "😀 Introduction.\n\nRepeated sentence.\n\nRepeated sentence.")
			app.Start(context.Background())
			failed := awaitStatus(t, app, item.ID, "failed")
			start := strings.LastIndex(item.Text, "Repeated sentence.")
			want := domain.TextLocation{StartUTF16: len(utf16.Encode([]rune(item.Text[:start]))), EndUTF16: len(utf16.Encode([]rune(item.Text)))}
			if failed.ErrorLocation == nil || *failed.ErrorLocation != want || failed.Error == nil || !strings.Contains(*failed.Error, failure.Error()) {
				t.Fatalf("missing exact failed range: %+v", failed)
			}
			if err := app.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := New(Options{DataDir: root, Engine: &fakeEngine{}})
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			saved, err := reopened.Get(item.ID)
			if err != nil || saved.ErrorLocation == nil || *saved.ErrorLocation != want {
				t.Fatalf("failure range did not survive restart: %+v, %v", saved, err)
			}
			if _, err = reopened.Action(item.ID, "retry"); err != nil {
				t.Fatal(err)
			}
			saved, err = reopened.Get(item.ID)
			if err != nil || saved.ErrorLocation != nil || saved.Error != nil {
				t.Fatalf("retry kept stale saved error details: %+v, %v", saved, err)
			}
			// Re-encoding through the store must retain the explicit null instead
			// of resurrecting the old JSON field from its compatibility map.
			if _, err = reopened.Rename(item.ID, "Renamed reading"); err != nil {
				t.Fatal(err)
			}
			saved, err = reopened.Get(item.ID)
			if err != nil || saved.ErrorLocation != nil {
				t.Fatalf("store resurrected stale error location: %+v, %v", saved, err)
			}
		})
	}
}

func TestSilentWaveformFailureIsNotANoSpeechNoOp(t *testing.T) {
	app, engine := newTestApp(t)
	engine.set(func(context.Context, string, string, float64) ([]float32, int, error) {
		return nil, 0, errors.New("The speech engine returned silent audio.")
	})
	item := createTest(t, app, "Readable words.")
	err := app.generate(context.Background(), item)
	var passage *passageError
	if err == nil || errors.Is(err, domain.ErrNoSpeech) || !errors.As(err, &passage) {
		t.Fatalf("runtime audio failure was discarded: %v", err)
	}
}
