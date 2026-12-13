package session

import (
	"GopherAI/common/aihelper"
	"GopherAI/common/code"
	"GopherAI/dao/message"
	sessionDao "GopherAI/dao/session"
	"GopherAI/model"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func GetUserSessionsByUserName(userName string) ([]model.SessionInfo, error) {
	sessions, err := sessionDao.GetSessionsByUserName(userName)
	if err != nil {
		return nil, err
	}
	list := make([]model.SessionInfo, 0, len(sessions))
	for _, s := range sessions {
		list = append(list, model.SessionInfo{SessionID: s.ID, Title: s.Title})
	}
	return list, nil
}

func title(q string) string {
	r := []rune(q)
	if len(r) > 80 {
		r = r[:80]
	}
	return string(r)
}

func CreateSessionAndSendMessage(ctx context.Context, userName string, userQuestion string) (string, string, code.Code) {
	newSession := &model.Session{
		ID:       uuid.New().String(),
		UserName: userName,
		Title:    title(userQuestion),
	}
	createdSession, err := sessionDao.CreateSession(newSession)
	if err != nil {
		log.Println("CreateSessionAndSendMessage CreateSession error:", err)
		return "", "", code.CodeServerBusy
	}
	manager := aihelper.GetGlobalManager()
	helper, err := manager.GetOrCreateAIHelper(userName, createdSession.ID)
	if err != nil {
		log.Println("CreateSessionAndSendMessage GetOrCreateAIHelper error:", err)
		return "", "", code.AIModelFail
	}
	aiResponse, err_ := helper.GenerateResponse(userName, ctx, userQuestion)
	if err_ != nil {
		log.Println("CreateSessionAndSendMessage GenerateResponse error:", err_)
		return "", "", code.AIModelFail
	}

	return createdSession.ID, aiResponse.Content, code.CodeSuccess
}

func CreateStreamSessionOnly(userName string, userQuestion string) (string, code.Code) {
	newSession := &model.Session{
		ID:       uuid.New().String(),
		UserName: userName,
		Title:    title(userQuestion),
	}
	createdSession, err := sessionDao.CreateSession(newSession)
	if err != nil {
		log.Println("CreateStreamSessionOnly CreateSession error:", err)
		return "", code.CodeServerBusy
	}
	return createdSession.ID, code.CodeSuccess
}

func ownedSession(user, id string) bool {
	s, err := sessionDao.GetSessionByID(id)
	return err == nil && s.UserName == user
}

func StreamMessageToExistingSession(ctx context.Context, userName string, sessionID string, userQuestion string, writer http.ResponseWriter) code.Code {
	if !ownedSession(userName, sessionID) {
		return code.CodeForbidden
	}
	flusher, ok := writer.(http.Flusher)
	if !ok {
		log.Println("StreamMessageToExistingSession: streaming unsupported")
		return code.CodeServerBusy
	}

	manager := aihelper.GetGlobalManager()
	helper, err := manager.GetOrCreateAIHelper(userName, sessionID)
	if err != nil {
		log.Println("StreamMessageToExistingSession GetOrCreateAIHelper error:", err)
		return code.AIModelFail
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	emit := func(kind, text string) {
		data, _ := json.Marshal(map[string]string{"type": kind, "text": text})
		if _, err := fmt.Fprintf(writer, "data: %s\n\n", data); err != nil {
			cancel()
			return
		}
		flusher.Flush()
	}
	ctx = context.WithValue(ctx, aihelper.ProgressKey{}, func(msg string) { emit("progress", msg) })
	cb := func(msg string) { emit("delta", msg) }
	_, err_ := helper.StreamResponse(userName, ctx, cb, userQuestion)
	if err_ != nil {
		log.Println("StreamMessageToExistingSession StreamResponse error:", err_)
		return code.AIModelFail
	}

	_, err = writer.Write([]byte("data: [DONE]\n\n"))
	if err != nil {
		log.Println("StreamMessageToExistingSession write DONE error:", err)
		return code.AIModelFail
	}
	flusher.Flush()

	return code.CodeSuccess
}

func ChatSend(ctx context.Context, userName string, sessionID string, userQuestion string) (string, code.Code) {
	if !ownedSession(userName, sessionID) {
		return "", code.CodeForbidden
	}
	manager := aihelper.GetGlobalManager()
	helper, err := manager.GetOrCreateAIHelper(userName, sessionID)
	if err != nil {
		log.Println("ChatSend GetOrCreateAIHelper error:", err)
		return "", code.AIModelFail
	}

	aiResponse, err_ := helper.GenerateResponse(userName, ctx, userQuestion)
	if err_ != nil {
		log.Println("ChatSend GenerateResponse error:", err_)
		return "", code.AIModelFail
	}

	return aiResponse.Content, code.CodeSuccess
}

func GetChatHistory(userName string, sessionID string) ([]model.History, code.Code) {
	s, err := sessionDao.GetSessionByID(sessionID)
	if err != nil || s.UserName != userName {
		return nil, code.CodeForbidden
	}
	messages, err := message.GetMessagesByOwner(userName, sessionID)
	if err != nil {
		return nil, code.CodeServerBusy
	}
	history := make([]model.History, 0, len(messages))

	for _, msg := range messages {
		history = append(history, model.History{
			IsUser:  msg.IsUser,
			Content: msg.Content,
		})
	}

	return history, code.CodeSuccess
}

func ChatStreamSend(ctx context.Context, userName string, sessionID string, userQuestion string, writer http.ResponseWriter) code.Code {
	return StreamMessageToExistingSession(ctx, userName, sessionID, userQuestion, writer)
}

func DeleteChatSession(userName, sessionID string) code.Code {
	s, err := sessionDao.GetSessionByID(sessionID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return code.CodeRecordNotFound
		}
		log.Println("DeleteChatSession GetSessionByID error:", err)
		return code.CodeServerBusy
	}
	if s.UserName != userName {
		return code.CodeForbidden
	}
	if err := aihelper.DeleteTask(context.Background(), sessionID, userName); err != nil {
		return code.CodeServerBusy
	}
	if err := message.DeleteMessagesBySessionID(sessionID); err != nil {
		log.Println("DeleteChatSession DeleteMessagesBySessionID error:", err)
		return code.CodeServerBusy
	}
	if err := sessionDao.DeleteSessionByUser(sessionID, userName); err != nil {
		log.Println("DeleteChatSession DeleteSessionByUser error:", err)
		return code.CodeServerBusy
	}
	aihelper.GetGlobalManager().RemoveAIHelper(userName, sessionID)
	return code.CodeSuccess
}
