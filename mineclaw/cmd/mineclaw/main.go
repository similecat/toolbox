package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"mineclaw/internal/agent"
	"mineclaw/internal/artifacts"
	"mineclaw/internal/config"
	"mineclaw/internal/llm"
	"mineclaw/internal/memory"
	"mineclaw/internal/mesh"
	"mineclaw/internal/notify"
	"mineclaw/internal/reports"
	"mineclaw/internal/scheduler"
	"mineclaw/internal/skills"
	"mineclaw/internal/skills/builtins"
	"mineclaw/internal/store"
)

func main() {
	cfgPath := flag.String("config", "", "Path to Mineclaw bootstrap YAML config")
	serverFlag := flag.String("server", "", "Toolbox server URL override")
	apiKeyFlag := flag.String("api-key", "", "Toolbox API key override")
	dataDirFlag := flag.String("data-dir", "", "Override data directory path")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	boot, err := config.LoadBootstrap(*cfgPath)
	if err != nil {
		logger.Error("failed to load bootstrap config", "error", err)
		os.Exit(1)
	}
	if *serverFlag != "" {
		boot.ServerURL = *serverFlag
	}
	if *apiKeyFlag != "" {
		boot.APIKey = *apiKeyFlag
	}
	if *dataDirFlag != "" {
		boot.DataDir = *dataDirFlag
	}
	if err := boot.Validate(); err != nil {
		logger.Error("invalid bootstrap config", "error", err)
		os.Exit(1)
	}
	if err := os.MkdirAll(boot.DataDir, 0o755); err != nil {
		logger.Error("failed to create data dir", "error", err)
		os.Exit(1)
	}

	dbPath := filepath.Join(boot.DataDir, "mineclaw.db")
	db, err := store.Open(dbPath)
	if err != nil {
		logger.Error("failed to open sqlite db", "error", err)
		os.Exit(1)
	}
	defer db.Close()

	cfgMgr, err := config.NewManager(db, boot.DataDir, boot.EncryptionKey, boot.Defaults)
	if err != nil {
		logger.Error("failed to init config manager", "error", err)
		os.Exit(1)
	}

	var endpoints []mesh.Endpoint
	if boot.ListenPort > 0 {
		endpoints = mesh.BuildLocalEndpoints("http", boot.ListenPort, false)
	}
	rt, err := mesh.NewRuntime(mesh.RuntimeConfig{
		ServerURL:            boot.ServerURL,
		APIKey:               boot.APIKey,
		VerifySSL:            boot.VerifySSL,
		WorkerID:             boot.WorkerID,
		WorkerName:           boot.WorkerName,
		MachineID:            boot.MachineID,
		HeartbeatIntervalSec: boot.HeartbeatIntervalSec,
		RelayWorkers:         boot.RelayWorkers,
		Endpoints:            endpoints,
		Logger:               logger,
	})
	if err != nil {
		logger.Error("failed to init mesh runtime", "error", err)
		os.Exit(1)
	}

	tr := llm.NewTransport(llm.TransportConfig{
		ServerURL:      boot.ServerURL,
		APIKey:         boot.APIKey,
		VerifySSL:      boot.VerifySSL,
		LocalMachineID: rt.MachineID(),
		LocalWorkerID:  rt.WorkerID(),
		PeerTokenFunc:  rt.PeerAuthToken,
		PreferP2P:      true,
	})
	llmClient := llm.NewFleetClient(tr)

	memStore := memory.NewStore(db)
	artStore := artifacts.NewStore(db, boot.DataDir, rt)
	skillMgr, err := skills.NewManager(db, cfgMgr, boot.DataDir)
	if err != nil {
		logger.Error("failed to init skill manager", "error", err)
		os.Exit(1)
	}
	repStore := reports.NewStore(db)
	notifier := notify.NewRouter(db, cfgMgr, artStore, notify.NewWebPusher(rt))
	sched := scheduler.NewScheduler(db, repStore, notifier, nil, logger)

	// Register built-in skills
	for _, regErr := range []error{
		builtins.RegisterFiles(skillMgr, boot.DataDir),
		builtins.RegisterWebSearch(skillMgr, cfgMgr, builtins.WebSearchOptions{}),
		builtins.RegisterVision(skillMgr, artStore, llmClient, cfgMgr),
		builtins.RegisterPDFTools(skillMgr, artStore),
		builtins.RegisterStockAnalysis(skillMgr, builtins.StockOptions{}),
		builtins.RegisterNovelWriter(skillMgr, artStore, boot.DataDir),
	} {
		if regErr != nil {
			logger.Error("failed to register built-in skill", "error", regErr)
			os.Exit(1)
		}
	}

	reg := agent.NewRegistry(skillMgr)
	reg.Register(cfgMgr.Tools()...)
	reg.Register(memStore.Tools()...)
	reg.Register(skillMgr.ManagementTools()...)
	reg.Register(repStore.Tools()...)
	reg.Register(notifier.Tools()...)
	reg.Register(sched.Tools(cfgMgr)...)

	eng := agent.NewEngine(agent.Dependencies{
		DB:        db,
		LLM:       llmClient,
		Config:    cfgMgr,
		Memory:    memStore,
		Artifacts: artStore,
		Skills:    skillMgr,
		Reports:   repStore,
		Notifier:  notifier,
		Scheduler: sched,
		Registry:  reg,
		Logger:    logger,
	})
	eng.RegisterHandlers(rt)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sched.Start(ctx)
	defer sched.Stop()

	if err := rt.Start(ctx); err != nil {
		logger.Error("failed to start mesh runtime", "error", err)
		os.Exit(1)
	}
	logger.Info("mineclaw agent running", "worker_id", rt.WorkerID(), "server_url", boot.ServerURL)

	<-ctx.Done()
	logger.Info("shutting down mineclaw agent...")
	shutCtx, cancelShut := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShut()
	rt.Stop(shutCtx)
	logger.Info("mineclaw shutdown complete")
}
