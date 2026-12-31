package main

import (
	"log"
	"net/http"
	"os"

	"opdeploy/internal/api"
	"opdeploy/internal/config"
	"opdeploy/internal/core"
	"opdeploy/internal/store"
)

func main() {
	cfg := config.Load()
	db, err := store.Open(cfg)
	if err != nil {
		log.Fatalf("数据库初始化失败（Linux/WSL2 控制端建议使用 MySQL 8 Compose 单实例）: %v", err)
	}
	c := core.New(db, cfg)
	router := api.NewRouter(c, cfg)
	addr := ":" + cfg.Port
	log.Printf("OPDeploy backend listening on %s | db=%s | llm=%s", addr, cfg.DBDriver, cfg.LLMBaseURL)
	if err := http.ListenAndServe(addr, router); err != nil {
		log.Println(err)
		os.Exit(1)
	}
}
