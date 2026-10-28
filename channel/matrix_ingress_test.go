package channel

import (
	"testing"
	"time"

	"ageage/conversation"
)

func TestMatrixDispatchWaitsForAdmissionNotHandlerCompletion(t *testing.T) {
	m := NewMatrix("https://hs.example", "@bot:example", "token", nil, nil, ChannelOptions{})
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	finishFirst := make(chan struct{})
	msg := IncomingMessage{ChannelID: "!room:example", SenderID: "@alice:example", Conversation: testMatrixTarget("$one")}
	m.dispatch(msg, func(IncomingMessage) string {
		close(firstStarted)
		<-finishFirst
		return ""
	})
	<-firstStarted
	m.dispatch(IncomingMessage{ChannelID: msg.ChannelID, SenderID: msg.SenderID, Conversation: testMatrixTarget("$two")}, func(IncomingMessage) string {
		close(secondStarted)
		return ""
	})
	select {
	case <-secondStarted:
		t.Fatal("second handler started before first input was admitted")
	default:
	}
	// Signal admission through the first message's runtime callback by using a
	// small explicit dispatch handler that captures it.
	// The first dispatch above has no external callback, so its handler return is
	// the fallback admission signal.
	close(finishFirst)
	select {
	case <-secondStarted:
	case <-time.After(time.Second):
		t.Fatal("second handler did not start after first handler returned")
	}
}

func TestMatrixDispatchAdvancesOnAdmissionWhileRunContinues(t *testing.T) {
	m := NewMatrix("https://hs.example", "@bot:example", "token", nil, nil, ChannelOptions{})
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	finishRun := make(chan struct{})
	first := make(chan IncomingMessage, 1)
	m.dispatch(IncomingMessage{ChannelID: "!room:example", SenderID: "@alice:example", Conversation: testMatrixTarget("$one")}, func(msg IncomingMessage) string {
		first <- msg
		close(firstStarted)
		<-finishRun
		return ""
	})
	msg := <-first
	<-firstStarted
	m.dispatch(IncomingMessage{ChannelID: "!room:example", SenderID: "@alice:example", Conversation: testMatrixTarget("$two")}, func(IncomingMessage) string {
		close(secondStarted)
		return ""
	})
	msg.Admitted()
	select {
	case <-secondStarted:
	case <-time.After(time.Second):
		t.Fatal("next handler waited for the first run to finish")
	}
	close(finishRun)
}

func testMatrixTarget(replyTo string) conversation.Target {
	return conversation.Target{ChannelType: "matrix", ChannelID: "!room:example", ThreadID: "$thread", SenderID: "@alice:example", ReplyTo: replyTo}
}

func TestMatrixAttachmentFollowupAssociationScopeAndExpiry(t *testing.T) {
	m := NewMatrix("https://hs.example", "@bot:example", "token", nil, []string{"@alice:example"}, ChannelOptions{})
	m.groupRooms["!room:example"] = true
	text := matrixEvent{Type: "m.room.message", Sender: "@alice:example", Content: map[string]interface{}{"msgtype": "m.text", "body": "@bot:example please inspect", "m.mentions": map[string]interface{}{"user_ids": []interface{}{"@bot:example"}}}}
	if _, ok := m.parseIncoming("!room:example", text); !ok {
		t.Fatal("explicitly mentioned text was rejected")
	}
	key := "!room:example\x00\x00@alice:example"
	m.ingressMu.Lock()
	m.followups[key] = time.Now().Add(15 * time.Second)
	m.ingressMu.Unlock()
	file := matrixEvent{Type: "m.room.message", Sender: "@alice:example", Content: map[string]interface{}{"msgtype": "m.image", "body": "photo.png", "url": "mxc://media/photo"}}
	if got, ok := m.parseIncoming("!room:example", file); !ok || !got.BotMentioned {
		t.Fatal("in-window same-sender attachment was not admitted")
	}

	m.followups[key] = time.Now().Add(-time.Second)
	if got, ok := m.parseIncoming("!room:example", file); !ok || got.BotMentioned {
		t.Fatal("expired association admitted unsolicited attachment")
	}
	m.followups["!other:example\x00\x00@alice:example"] = time.Now().Add(time.Minute)
	if got, ok := m.parseIncoming("!room:example", file); !ok || got.BotMentioned {
		t.Fatal("cross-room association admitted attachment")
	}
	m.followups["!room:example\x00$other-thread\x00@alice:example"] = time.Now().Add(time.Minute)
	threadedFile := file
	threadedFile.Content = map[string]interface{}{"msgtype": "m.image", "body": "photo.png", "url": "mxc://media/photo", "m.relates_to": map[string]interface{}{"rel_type": "m.thread", "event_id": "$thread"}}
	if got, ok := m.parseIncoming("!room:example", threadedFile); !ok || !got.BotMentioned {
		t.Fatal("established-thread attachment lost thread eligibility")
	}
	// A valid association remains available for multiple attachment events.
	m.followups[key] = time.Now().Add(15 * time.Second)
	if got, ok := m.parseIncoming("!room:example", file); !ok || !got.BotMentioned {
		t.Fatal("first follow-up attachment was not admitted")
	}
	if got, ok := m.parseIncoming("!room:example", file); !ok || !got.BotMentioned {
		t.Fatal("second follow-up attachment was not admitted")
	}
	m.followups[key] = time.Now().Add(time.Minute)
	file.Sender = "@bob:example"
	if _, ok := m.parseIncoming("!room:example", file); ok {
		t.Fatal("disallowed sender attachment was accepted")
	}
}
