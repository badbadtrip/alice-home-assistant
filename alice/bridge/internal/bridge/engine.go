// Modified for Alice Gemini Bridge: native acknowledgement, persona and microphone control fixes.
package bridge

import (
	"context"
	"encoding/json/v2"
	"errors"
	"quasarbridge/internal/dialogue"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"quasarbridge/internal/llm"
	"quasarbridge/internal/nowplaying"
	"quasarbridge/internal/playback"
	"quasarbridge/internal/sendspin"
	"quasarbridge/internal/telemetry"
	"quasarbridge/internal/webaddress"
)

type Completer interface {
	Complete(context.Context, []llm.Message, bool) (string, error)
}
type HomeHandler interface {
	Handle(context.Context, string) (string, error)
}
type SpeakerRelay interface {
	RelayRoom(string) bool
	Relay(context.Context, string, string) error
}
type RoomPlayerRelay interface {
	RelayPlayer(context.Context, string, string) error
}
type Engine struct {
	Activity     func(telemetry.Event)
	SystemPrompt string
	LLM          Completer
	Assistant    Completer
	Home         HomeHandler
	// MusicAssistant plays Music Assistant on this speaker; nil without the app link.
	MusicAssistant MusicAssistantPlayer
	// AirPlay is the receiver built into the bridge; nil when it could not be set up.
	AirPlay      AirPlayPlayer
	NowPlaying   nowplaying.Source
	Silencer     interface{ Silence(context.Context) error }
	Dialogue     *dialogue.Store
	dialogueOnce sync.Once
	routing      atomic.Pointer[RoutingPolicy]
	sleep        sleepState
}

func (e *Engine) dialogue() *dialogue.Store {
	e.dialogueOnce.Do(func() {
		if e.Dialogue == nil {
			e.Dialogue = dialogue.New(dialogue.DefaultConfig())
		}
	})
	return e.Dialogue
}

// Prepare reserves this speaker's request before ASR/classification can finish late.
func (e *Engine) Prepare(ctx context.Context) context.Context {
	if ctx.Err() != nil {
		return ctx
	}
	ctx, _, _ = e.dialogue().Start(ctx)
	return ctx
}

// ListenAfterRoute identifies replies that cannot start silent media playback.
func (e *Engine) ListenAfterRoute(decision RouteDecision) bool {
	return decision.Route == "home" || (decision.Route == "llm" && e.Assistant == nil)
}

func (e *Engine) Resolve(ctx context.Context, text string) (Resolution, error) {
	return e.ResolveDecision(ctx, text, e.Decide(ctx, text))
}
func (e *Engine) ResolveDecision(ctx context.Context, text string, decision RouteDecision) (resolution Resolution, resolveErr error) {
	ctx, activity := telemetry.Begin(ctx, text, decision.Route, decision.Source)
	defer func() {
		if e.Activity != nil {
			err := resolveErr
			if err == nil {
				err = ctx.Err()
			}
			e.Activity(activity.Finish(resolution.Route, err, resolution.Answer != ""))
		}
	}()
	route := decision.Route
	if decision.prepared {
		ctx = e.dialogue().Use(ctx, decision.ticket)
	} else {
		ctx = e.Prepare(ctx)
	}
	_, _, ticket := e.dialogue().Start(ctx)
	if ctx.Err() != nil {
		return Resolution{Route: route}, ctx.Err()
	}

	if !e.dialogue().Current(ctx, ticket) {
		return Resolution{Route: route}, context.Canceled
	}
	if decision.Source == "dialogue_retry" {
		return e.retryQuestion(ctx, ticket)
	}
	if decision.Source == "dialogue_reset" {
		e.dialogue().ClearReplay(ctx, ticket)
		if !e.dialogue().Clear(ctx, ticket) {
			return Resolution{Route: route}, context.Canceled
		}
		return Resolution{Route: "llm", Answer: "Начинаем новый разговор."}, nil
	}
	// A new topic ends the conversation, but "тише" in the middle of one does not.
	aside := route == "playback" || decision.Rule == "playback_and_volume" || decision.Rule == "speaker_playback"
	if route != "llm" && !aside && !e.dialogue().Clear(ctx, ticket) {
		return Resolution{Route: route}, context.Canceled
	}
	result := Resolution{Route: route}
	switch route {
	case "playback":
		if decision.Source == "relay" {
			room, message, _ := playback.Relay(text)
			result.Answer = Reply("relay_sent", "Передала.")
			if err := e.Home.(SpeakerRelay).Relay(ctx, room, message); err != nil {
				result.Answer = Reply("relay_failed", "Не получилось передать: колонка не отвечает.")
			}
			return result, nil
		}
		if decision.Source == "room_player" {
			action, room, _ := playback.RoomCommand(text)
			if relay, ok := e.Home.(RoomPlayerRelay); ok {
				if err := relay.RelayPlayer(ctx, room, action); err != nil {
					result.Answer = Reply("relay_failed", "Не получилось выполнить: колонка не отвечает.")
				} else {
					result.Answer = Reply("home_done", "Готово.")
				}
				return result, nil
			}
			return Resolution{Route: "yandex"}, nil
		}
		if decision.Source == "sleep_timer" {
			duration, cancel, status, _ := playback.ParseSleepTimer(text)
			result.Answer = e.handleSleepTimer(duration, cancel, status)
			return result, nil
		}
		if decision.Source == "airplay_switch" {
			result.Answer = e.switchAirPlay(ctx, text)
			return result, nil
		}
		if decision.Source == "what_playing" {
			result.Answer = e.whatPlayingAnswer(ctx)
			return result, nil
		}
		if decision.Source == "airplay_control" {
			action := airPlayActions[playback.Command(text)]
			if err := e.AirPlay.Control(ctx, action); err != nil {
				result.Answer = Reply("airplay_refused", "Телефон не принял команду. Управляйте музыкой на нём.")
			}
			return result, nil
		}
		if decision.Source == "ma_control" {
			if err := e.MusicAssistant.Control(ctx, maActions[playback.Command(text)]); err != nil {
				result.Answer = Reply("ma_down", "Music Assistant сейчас не отвечает.")
			}
			return result, nil
		}
		if decision.Source == "ma_play" {
			kind, query, found := playback.Search(text)
			if !found {
				kind, query = "", ""
			}
			err := e.MusicAssistant.Play(ctx, kind, query)
			switch {
			case errors.Is(err, sendspin.ErrNotFound):
				result.Answer = Reply("ma_not_found", "Не нашла это в Music Assistant.")
			case err != nil:
				result.Answer = Reply("ma_down", "Music Assistant сейчас не отвечает.")
			}
			return result, nil
		}
		return Resolution{Route: "yandex"}, nil
	case "home":
		if e.Home == nil {
			return Resolution{Route: "yandex"}, nil
		}
		var answer string
		var err error
		if decision.Source == "voice_phrase" {
			handler, ok := e.Home.(interface {
				HandleVoice(context.Context, string) (string, error)
			})
			if !ok {
				return result, errors.New("voice handler unavailable")
			}
			answer, err = handler.HandleVoice(ctx, text)
		} else {
			answer, err = e.Home.Handle(ctx, text)
		}
		if errors.Is(err, llm.ErrDisabled) {
			return Resolution{Route: "yandex"}, nil
		}
		result.Answer = answer
		return result, err
	case "llm":
		answer, err := e.Fallback(ctx, text)
		if errors.Is(err, llm.ErrDisabled) {
			return Resolution{Route: "yandex"}, nil
		}
		return answer, err
	default:
		return Resolution{Route: "yandex"}, nil
	}
}
func (e *Engine) Fallback(ctx context.Context, text string) (fallbackResult Resolution, fallbackErr error) {
	if e.Activity != nil && !telemetry.HasTrace(ctx) {
		var trace *telemetry.Trace
		ctx, trace = telemetry.Begin(ctx, text, "llm", "native_refusal")
		defer func() {
			err := fallbackErr
			if err == nil {
				err = ctx.Err()
			}
			e.Activity(trace.Finish(fallbackResult.Route, err, fallbackResult.Answer != ""))
		}()
	}
	if strings.Contains(strings.ToLower(text), "сайт") {
		text = webaddress.Normalize(text)
	}
	r := Resolution{Route: "llm"}
	if e.LLM == nil && e.Assistant == nil {
		return r, errors.New("LLM is not configured")
	}
	answerer := e.LLM
	if e.Assistant != nil {
		answerer = e.Assistant
	}
	ctx, snapshot, ticket := e.dialogue().Start(ctx)
	if !e.dialogue().Current(ctx, ticket) {
		return r, context.Canceled
	}
	messages := []llm.Message{{Role: "system", Content: "Ты голосовой помощник пользователя. Отвечай по-русски, кратко и по существу, обычно до трёх предложений. Ответ будет прочитан вслух: без Markdown и служебных рассуждений. Выполняй внешние действия только доступными инструментами по явному запросу пользователя. Не заявляй о выполнении действий без успешного результата инструмента; если инструмента нет, прямо скажи об этом. Для Home Assistant есть отдельный обработчик умного дома."}}
	messages = append(messages, snapshot.Messages...)
	messages = append(messages, llm.Message{Role: "user", Content: text})
	private := snapshot.PrivateHistory
	if e.SystemPrompt != "" {
		messages[0].Content += "\n" + e.SystemPrompt
	}
	var answer string
	var err error
	if contextual, ok := answerer.(interface {
		CompleteDialogue(context.Context, []llm.Message, bool) (string, bool, error)
	}); ok {
		answer, private, err = contextual.CompleteDialogue(ctx, messages, private)
	} else {
		answer, err = answerer.Complete(ctx, messages, false)
	}
	if !e.dialogue().Current(ctx, ticket) {
		return r, context.Canceled
	}
	if err == nil {
		if !e.dialogue().Commit(ctx, ticket, text, answer, private) {
			return r, context.Canceled
		}
	}
	r.Answer = answer
	return r, err
}
func containsOne(text string, needles []string) bool {
	for _, s := range needles {
		if strings.Contains(text, s) {
			return true
		}
	}
	return false
}
func (e *Engine) SetRouting(cfg RoutingConfig) error {
	p, err := CompileRouting(cfg)
	if err != nil {
		return err
	}
	e.routing.Store(p)
	return nil
}

// MusicAssistantPlayer is the speaker's Music Assistant player.
type MusicAssistantPlayer interface {
	Streaming() bool
	Control(ctx context.Context, action string) error
	Play(ctx context.Context, kind, query string) error
}

// maActions maps spoken controls to Music Assistant; "restart" has no command there.
var maActions = map[string]string{"pause": "pause", "resume": "play", "next": "next", "previous": "previous", "stop": "stop"}

func (e *Engine) maStreaming() bool { return e.MusicAssistant != nil && e.MusicAssistant.Streaming() }

// wantsMusicAssistant: a music request goes to Music Assistant when the panel chose it.
func (e *Engine) wantsMusicAssistant(text string) bool {
	if e.MusicAssistant == nil || e.musicSource() != "music_assistant" {
		return false
	}
	if _, _, found := playback.Search(text); found {
		return true
	}
	return playback.Start(text) || playback.MusicAsk(text)
}

func (e *Engine) musicSource() string {
	if source, ok := e.Home.(interface{ MusicSource() string }); ok {
		return source.MusicSource()
	}
	return ""
}

// PlayerControl serves the panel: the player that owns the speaker takes the action.
func (e *Engine) PlayerControl(ctx context.Context, action string) error {
	switch action {
	case "pause", "resume", "next", "previous":
	case "silence":
		// One button stops whatever sounds: every player and Alice herself.
		if e.maStreaming() {
			_ = e.MusicAssistant.Control(ctx, "pause")
		}
		e.pauseAirPlay(ctx)
		if e.Silencer == nil {
			return nil
		}
		return e.Silencer.Silence(ctx)
	default:
		return errors.New("unknown player action")
	}
	switch e.controlTarget(action) {
	case "airplay":
		if err := e.AirPlay.Control(ctx, airPlayActions[action]); err != nil {
			return errors.Join(ErrAirPlayRefused, err)
		}
		return nil
	case "music_assistant":
		return e.MusicAssistant.Control(ctx, maActions[action])
	}
	return errors.New("nothing is playing")
}
func (e *Engine) policy() *RoutingPolicy {
	if p := e.routing.Load(); p != nil {
		return p
	}
	return builtInRouting
}

type RoutingStatus struct {
	Revision    string
	ActiveRules int
}

func (e *Engine) RoutingStatus() RoutingStatus {
	p := e.policy()
	return RoutingStatus{Revision: p.revision, ActiveRules: len(p.rules)}
}
func (e *Engine) IsRefusal(text string) bool { return e.policy().isRefusal(text) }
func IsRefusal(text string) bool             { return builtInRouting.isRefusal(text) }
func (e *Engine) Decide(ctx context.Context, text string) (decision RouteDecision) {
	ctx, snapshot, ticket := e.dialogue().Start(ctx)
	defer func() {
		// Choose the cloud path before Native can start local progress/TTS.
		if decision.Route == "home" && e.Home == nil {
			decision.Route = "yandex"
			decision.Source = "home_disabled"
		}
		decision.ticket = ticket
		decision.prepared = true
	}()
	if matcher, ok := e.Home.(interface {
		MatchVoice(context.Context, string) bool
	}); ok && matcher.MatchVoice(ctx, text) {
		return RouteDecision{Route: "home", Source: "voice_phrase"}
	}
	p := e.policy()
	if isRetryCommand(text) {
		return RouteDecision{Route: "llm", Source: "dialogue_retry"}
	}
	if dialogue.IsReset(text) {
		if h, ok := e.Home.(interface{ ResetPending(context.Context) }); ok {
			h.ResetPending(ctx)
		}
		return RouteDecision{Route: "llm", Source: "dialogue_reset"}
	}
	if relay, ok := e.Home.(SpeakerRelay); ok {
		// Only a known room counts: "скажи в двух словах" stays with Alice.
		if room, _, found := playback.Relay(text); found && relay.RelayRoom(room) {
			return RouteDecision{Route: "playback", Source: "relay"}
		}
		if _, room, found := playback.RoomCommand(text); found && relay.RelayRoom(room) {
			if _, canPlayer := e.Home.(RoomPlayerRelay); canPlayer {
				return RouteDecision{Route: "playback", Source: "room_player"}
			}
		}
	}
	if _, _, _, ok := playback.ParseSleepTimer(text); ok && (e.airPlayPlaying() || e.maStreaming() || e.SleepTimerUntil() > 0) {
		return RouteDecision{Route: "playback", Source: "sleep_timer"}
	}
	if _, ok := playback.AirPlaySwitch(text); ok {
		if _, can := e.AirPlay.(AirPlaySwitcher); can {
			return RouteDecision{Route: "playback", Source: "airplay_switch"}
		}
	}
	if playback.WhatPlaying(text) && (e.airPlayConnected() || e.maStreaming()) {
		return RouteDecision{Route: "playback", Source: "what_playing"}
	}
	if action := playback.Command(text); action != "" {
		switch e.controlTarget(action) {
		case "airplay":
			return RouteDecision{Route: "playback", Source: "airplay_control"}
		case "music_assistant":
			return RouteDecision{Route: "playback", Source: "ma_control"}
		}
	}
	if e.wantsMusicAssistant(text) {
		return RouteDecision{Route: "playback", Source: "ma_play"}
	}
	if playback.MusicAsk(text) {
		// Any music Alice starts takes the speaker from the phone.
		e.pauseAirPlay(ctx)
	}
	if e.musicSource() != "music_assistant" && e.maStreaming() && playback.MusicAsk(text) {
		// Stock music takes over, so Music Assistant must not keep playing under it.
		_ = e.MusicAssistant.Control(ctx, "pause")
	}
	if matcher, ok := e.Home.(interface {
		MatchDevice(context.Context, string) bool
	}); ok && matcher.MatchDevice(ctx, text) {
		return RouteDecision{Route: "home", Source: "device_name"}
	}
	if d, ok := p.match(text); ok {
		return d
	}
	if h, ok := e.Home.(interface{ HasPending(context.Context) bool }); ok && h.HasPending(ctx) {
		return RouteDecision{Route: "home", Source: "home_clarification"}
	}
	if len(snapshot.Messages) > 0 && dialogue.IsFollowup(text) {
		return RouteDecision{Route: "llm", Source: "dialogue"}
	}
	if p.defaultRoute != "classify" {
		return RouteDecision{Route: p.defaultRoute, Source: "default"}
	}
	failed := RouteDecision{Route: p.classifier.OnError, Source: "classifier_error"}
	if e.LLM == nil {
		return failed
	}
	classCtx, cancel := context.WithTimeout(ctx, time.Duration(p.classifier.TimeoutMS)*time.Millisecond)
	defer cancel()
	messages := []llm.Message{{Role: "system", Content: p.classifier.Prompt}}
	messages = append(messages, snapshot.Messages...)
	messages = append(messages, llm.Message{Role: "user", Content: text})
	answer, err := e.LLM.Complete(classCtx, messages, true)
	if err != nil {
		return failed
	}
	var choice struct {
		Route string `json:"route"`
	}
	if json.Unmarshal([]byte(answer), &choice) != nil || !directRoute(choice.Route) {
		return failed
	}
	return RouteDecision{Route: choice.Route, Source: "classifier"}
}
