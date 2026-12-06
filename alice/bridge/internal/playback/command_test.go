package playback

import "testing"

func TestVoicePlaybackCommands(t *testing.T) {
	for _, tc := range []struct{ text, action string }{
		{"Следующий трек", "next"}, {"Алиса, включи следующую песню!", "next"}, {"Переключи на следующий трек", "next"}, {"Дальше", "next"},
		{"Следующая песня", "next"}, {"Вперёд", "next"}, {"Предыдущая песня", "previous"}, {"Назад", "previous"}, {"Сначала", "restart"},
		{"Предыдущий трек", "previous"}, {"Включи предыдущую песню", "previous"}, {"Верни предыдущий трек", "previous"},
		{"Поставь музыку на паузу", "pause"}, {"Пауза", "pause"}, {"Приостанови воспроизведение", "pause"},
		{"Продолжи", "resume"}, {"Продолжай музыку", "resume"}, {"Сними с паузы", "resume"}, {"Возобнови воспроизведение", "resume"},
		{"Хватит", "stop"}, {"Стоп", "stop"}, {"Останови музыку", "stop"}, {"Выключи музыку", "stop"},
		{"Начни песню сначала", "restart"}, {"Включи текущий трек сначала", "restart"},
	} {
		if got := Command(tc.text); got != tc.action {
			t.Errorf("%q: got %q want %q", tc.text, got, tc.action)
		}
	}
	for _, text := range []string{"Не переключай трек", "Как включить следующий трек", "Расскажи про предыдущую песню", "Продолжи объяснять код", "Поставь таймер на паузу", "Включи музыку с сайта audio.example/music", "Следующий вопрос", "Назад в историю", "Хватит ли памяти", "Включи свет", "Громче", "Не продолжай музыку"} {
		if got := Command(text); got != "" {
			t.Errorf("false action %q: %s", text, got)
		}
	}
}

func TestMusicAsk(t *testing.T) {
	for text, want := range map[string]bool{"Включи группу Кино": true, "Алиса, поставь песню": true, "Включи плейлист бег": true, "Включи свет": false, "Включи следующий трек": false} {
		if MusicAsk(text) != want {
			t.Errorf("%q", text)
		}
	}
}

func TestCommandsAsPeopleSayThem(t *testing.T) {
	for _, tc := range []struct{ text, action string }{
		{"Ну, Алиса, пауза", "pause"}, {"Слушай, дальше", "next"}, {"А продолжи", "resume"}, {"Окей, назад", "previous"},
		{"Пауза, плиз", "pause"}, {"Алиса, дальше пожалуйста", "next"}, {"Ладно, хватит", "stop"}, {"Эй, стоп сейчас", "stop"},
		{"Харэ", "stop"}, {"Стопэ", "stop"}, {"Играй", "resume"}, {"Переключи трек", "next"}, {"Переключи песню", "next"},
	} {
		if got := Command(tc.text); got != tc.action {
			t.Errorf("%q: got %q want %q", tc.text, got, tc.action)
		}
	}
	// Fillers alone or around something else are not commands.
	for _, text := range []string{"Ну", "Слушай", "Ну назад в будущее", "Стоп-кран", "Играй в шахматы", "Так держать", "Окей гугл"} {
		if got := Command(text); got != "" {
			t.Errorf("false action %q: %s", text, got)
		}
	}
	if got := normalize("ну"); got != "ну" {
		t.Errorf("a lone filler stays: %q", got)
	}
}

func TestWhatPlayingRecognizesTrackQuestions(t *testing.T) {
	for _, text := range []string{"что играет", "Алиса, что сейчас играет?", "что за трек", "кто поёт", "как называется песня"} {
		if !WhatPlaying(text) {
			t.Errorf("WhatPlaying(%q) = false", text)
		}
	}
	for _, text := range []string{"включи музыку", "поставь на паузу"} {
		if WhatPlaying(text) {
			t.Errorf("WhatPlaying(%q) = true", text)
		}
	}
}

func TestParseSleepTimerAndRoomCommand(t *testing.T) {
	if d, cancel, status, ok := ParseSleepTimer("Алиса, выключи музыку через полчаса"); !ok || cancel || status || d.Minutes() != 30 {
		t.Fatalf("half hour: d=%v cancel=%v status=%v ok=%v", d, cancel, status, ok)
	}
	if d, _, _, ok := ParseSleepTimer("поставь таймер сна на двадцать пять минут"); !ok || d.Minutes() != 25 {
		t.Fatalf("twenty five: d=%v ok=%v", d, ok)
	}
	if _, cancel, _, ok := ParseSleepTimer("отмени таймер сна"); !ok || !cancel {
		t.Fatalf("cancel failed: ok=%v cancel=%v", ok, cancel)
	}
	if _, _, status, ok := ParseSleepTimer("сколько осталось до выключения музыки"); !ok || !status {
		t.Fatalf("status failed: ok=%v status=%v", ok, status)
	}

	if action, room, ok := RoomCommand("поставь паузу на кухне"); !ok || action != "pause" || room != "кухне" {
		t.Fatalf("room command 1: action=%q room=%q ok=%v", action, room, ok)
	}
	if action, room, ok := RoomCommand("дальше в спальне"); !ok || action != "next" || room != "спальне" {
		t.Fatalf("room command 2: action=%q room=%q ok=%v", action, room, ok)
	}
}
