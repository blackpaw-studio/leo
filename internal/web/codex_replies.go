package web

import (
	"slices"

	"github.com/blackpaw-studio/leo/internal/chat"
	"github.com/blackpaw-studio/leo/internal/codexapp"
)

// followCodexTurns hands Leo Chat the turns of every codex agent behind an
// app-server: chat takes their replies from there instead of from a Stop hook.
func (s *Server) followCodexTurns() {
	if s.codex == nil {
		return
	}
	s.codex.OnTurns(func(agent string, read codexapp.ThreadTurns) {
		if last := newestFinished(read.Turns); last != nil && last.Status == codexapp.TurnCompleted {
			s.chat.OnTurns(agent, chatTurnItems(read.Turns), last.FinalText())
		}
	})
}

func newestFinished(turns []codexapp.Turn) *codexapp.Turn {
	for i := range slices.Backward(turns) {
		if turns[i].Finished() {
			return &turns[i]
		}
	}
	return nil
}

// chatTurnItems lists what chat reads of turns, oldest first. A turn another
// one follows has ended, even when codex still calls it running: it died in
// the middle.
func chatTurnItems(turns []codexapp.Turn) []chat.TurnItem {
	var items []chat.TurnItem
	for i, turn := range turns {
		for _, item := range turn.Items {
			switch item.Type {
			case codexapp.ItemUserMessage:
				items = append(items, chat.TurnItem{Kind: chat.TurnUserMessage, Text: item.UserText(), ClientID: item.ClientID})
			case codexapp.ItemAgentMessage:
				items = append(items, chat.TurnItem{Kind: chat.TurnAgentMessage, Text: item.Text})
			case codexapp.ItemMCPToolCall:
				items = append(items, chat.TurnItem{Kind: chat.TurnToolCall, Tool: item.Tool})
			}
		}
		if turn.Finished() || i < len(turns)-1 {
			items = append(items, chat.TurnItem{Kind: chat.TurnEnded, Completed: turn.Status == codexapp.TurnCompleted})
		}
	}
	return items
}
