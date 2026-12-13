package router

import (
	"GopherAI/controller/session"

	"github.com/gin-gonic/gin"
)

func AIRouter(r *gin.RouterGroup) {

	{
		r.GET("/preferences", session.Preferences)
		r.PUT("/preferences", session.Preferences)
		r.DELETE("/preferences", session.Preferences)
		r.GET("/chat/sessions", session.GetUserSessionsByUserName)
		r.POST("/chat/send-new-session", session.CreateSessionAndSendMessage)
		r.POST("/chat/send", session.ChatSend)
		r.POST("/chat/history", session.ChatHistory)
		r.POST("/chat/delete-session", session.DeleteChatSession)
		r.POST("/chat/send-stream-new-session", session.CreateStreamSessionAndSendMessage)
		r.POST("/chat/send-stream", session.ChatStreamSend)
	}
}
