package main

import (
	"GopherAI/common/mysql"
	"GopherAI/common/rabbitmq"
	"GopherAI/common/rag"
	"GopherAI/common/redis"
	"GopherAI/config"
	"GopherAI/router"
	"context"
	"fmt"
	"log"
	"os"

	"github.com/joho/godotenv"
)

func init() {
	err := godotenv.Load("Env.env")
	if err != nil {
		log.Fatal("Error loading .env file")
	}
}

func main() {
	conf := config.GetConfig()
	host := conf.MainConfig.Host
	port := conf.MainConfig.Port
	//初始化mysql
	if err := mysql.InitMysql(); err != nil {
		log.Println("InitMysql error , " + err.Error())
		return
	}
	// 索引 Info 目录知识库到 Qdrant
	ragSvc := rag.GetService()
	if ragSvc.Enabled() {
		if err := ragSvc.IndexFromInfo(context.Background()); err != nil {
			log.Printf("RAG index warning: %v", err)
		}
	} else {
		log.Println("RAG disabled: configure OLLAMA_EMBEDDING_MODEL and Qdrant in Env.env to enable")
	}

	//初始化redis
	redis.Init()
	log.Println("redis init success  ")
	if os.Getenv("GOAI_LEGACY_MESSAGE_CONSUMER") == "1" {
		rabbitmq.InitRabbitMQ()
		log.Println("legacy rabbitmq consumer started")
	}
	r := router.InitRouter()
	err := r.Run(fmt.Sprintf("%s:%d", host, port))
	if err != nil {
		panic(err)
	}
}
