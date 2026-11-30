package main

import (
	"fmt"
	"log"
	"time"

	"karl/internal"
	"karl/internal/api"
	ng "karl/internal/ng_protocol"
	"karl/internal/ng_protocol/commands"
	"karl/internal/recording"
)

// initializeServices initializes all service components
func (k *KarlServer) initializeServices() error {
	// Initialize Worker Pool
	internal.InitWorkerPool()

	// Initialize Session Registry
	if err := k.initializeSessionRegistry(); err != nil {
		return err
	}

	// Initialize RTCP Handler
	if err := k.initializeRTCPHandler(); err != nil {
		return err
	}

	// Initialize FEC Handler
	k.initializeFECHandler()

	// Initialize WebRTC
	if err := k.startWebRTC(); err != nil {
		return err
	}

	// Initialize Database connections
	if err := k.initializeDatabases(); err != nil {
		return err
	}

	// Initialize HEP/Homer exporter (must precede the NG listener so the
	// answer handler and listener can be wired with the exporter)
	k.initializeHEP()

	// Initialize NG Socket Listener
	if err := k.initializeNGSocketListener(); err != nil {
		log.Printf("Warning: NG socket listener not started: %v", err)
	}

	// Initialize Unix Socket Listener (legacy)
	k.initializeUnixSocketListener()

	// Initialize REST API
	if err := k.initializeRESTAPI(); err != nil {
		log.Printf("Warning: REST API not started: %v", err)
	}

	// Initialize Recording System
	if err := k.initializeRecording(); err != nil {
		log.Printf("Warning: Recording system not started: %v", err)
	}

	// Initialize SIPREC recorder (RFC 7865/7866)
	k.initializeSIPREC()

	// Initialize API endpoints
	k.initializeAPIServer()

	// Start SIP registration with cancelable context
	k.startSIPRegistration()

	// Initialize Cluster Manager (requires Redis)
	k.initializeCluster()

	log.Println("All services initialized successfully")
	return nil
}

// initializeCluster starts the cluster manager if Redis and clustering are enabled.
func (k *KarlServer) initializeCluster() {
	k.mu.RLock()
	config := k.config
	k.mu.RUnlock()

	if config.Cluster == nil || !config.Cluster.Enabled || k.redisCache == nil || k.redisCache.Client == nil {
		return
	}

	adapter := internal.NewRedisGoAdapter(k.redisCache.Client)
	clusterCfg := internal.DefaultClusterConfig(
		config.Cluster.NodeID,
		config.Cluster.NodeAddress,
		adapter,
	)
	if config.Cluster.QuorumSize > 0 {
		clusterCfg.QuorumSize = config.Cluster.QuorumSize
	}
	if config.Cluster.ReplicationFactor > 0 {
		clusterCfg.ReplicationFactor = config.Cluster.ReplicationFactor
	}
	clusterCfg.EnableFencing = config.Cluster.EnableFencing

	k.clusterManager = internal.NewClusterManager(clusterCfg)
	if err := k.clusterManager.Start(k.ctx); err != nil {
		log.Printf("Warning: cluster manager failed to start: %v", err)
		return
	}
	log.Println("Cluster manager initialized")
}

// initializeHEP starts the HEP/Homer exporter if configured.
func (k *KarlServer) initializeHEP() {
	k.mu.RLock()
	config := k.config
	k.mu.RUnlock()

	if config.HEP == nil || !config.HEP.Enabled || config.HEP.ServerAddr == "" {
		log.Println("HEP/Homer exporter disabled in configuration")
		return
	}

	exporter, err := internal.NewHEPExporter(*config.HEP)
	if err != nil {
		log.Printf("Warning: HEP exporter failed to connect: %v", err)
		return
	}
	k.hepExporter = exporter
	log.Printf("HEP exporter connected to %s", config.HEP.ServerAddr)
}

// initializeSessionRegistry initializes the session registry
func (k *KarlServer) initializeSessionRegistry() error {
	k.mu.RLock()
	config := k.config
	k.mu.RUnlock()

	sessionTTL := 1 * time.Hour
	if config.Sessions != nil && config.Sessions.SessionTTL > 0 {
		sessionTTL = time.Duration(config.Sessions.SessionTTL) * time.Second
	}

	var opts []func(*internal.SessionRegistry)
	if config.Sessions != nil && config.Sessions.MaxSessions > 0 {
		opts = append(opts, internal.WithMaxSessions(config.Sessions.MaxSessions))
	}
	k.sessionRegistry = internal.NewSessionRegistry(sessionTTL, opts...)

	// Track session lifecycle for graceful shutdown drain and metrics.
	if k.shutdownMgr != nil {
		mgr := k.shutdownMgr
		// Reject new sessions once the drain starts instead of letting them be
		// created (and then double-counted) mid-drain.
		k.sessionRegistry.SetSessionCreationGate(func() bool {
			return mgr.IsAcceptingConnections()
		})
		k.sessionRegistry.SetOnSessionCreate(func(_ *internal.MediaSession) {
			// Gate could refuse creation concurrently; IncrementConnections
			// returning false means the session must not be counted.
			_ = mgr.IncrementConnections()
		})
	}

	k.sessionRegistry.SetOnSessionEnd(func(session *internal.MediaSession) {
		session.Lock()
		if session.Stats.Duration > 0 {
			internal.RecordSessionDuration(session.Stats.Duration)
		}
		session.Unlock()
		internal.SetActiveSessionCount(k.sessionRegistry.GetActiveCount())
		if k.shutdownMgr != nil {
			k.shutdownMgr.DecrementConnections()
		}
	})

	log.Println("Session registry initialized")
	return nil
}

// initializeRTCPHandler initializes the RTCP handler
func (k *KarlServer) initializeRTCPHandler() error {
	k.mu.RLock()
	config := k.config
	k.mu.RUnlock()

	rtcpConfig := &internal.RTCPInternalConfig{
		Enabled:     true,
		Interval:    5 * time.Second,
		ReducedSize: false,
		MuxEnabled:  true,
	}

	if config.RTCP != nil {
		rtcpConfig.Enabled = config.RTCP.Enabled
		if config.RTCP.Interval > 0 {
			rtcpConfig.Interval = time.Duration(config.RTCP.Interval) * time.Second
		}
		rtcpConfig.ReducedSize = config.RTCP.ReducedSize
		rtcpConfig.MuxEnabled = config.RTCP.MuxEnabled
	}

	k.rtcpHandler = internal.NewRTCPHandler(rtcpConfig)
	k.rtcpHandler.Start()

	log.Println("RTCP handler initialized")
	return nil
}

// initializeFECHandler initializes the FEC handler
func (k *KarlServer) initializeFECHandler() {
	k.mu.RLock()
	config := k.config
	k.mu.RUnlock()

	fecConfig := internal.DefaultFECConfig()

	if config.FEC != nil {
		fecConfig.Enabled = config.FEC.Enabled
		if config.FEC.BlockSize > 0 {
			fecConfig.BlockSize = config.FEC.BlockSize
		}
		if config.FEC.Redundancy > 0 {
			fecConfig.Redundancy = config.FEC.Redundancy
		}
		fecConfig.AdaptiveMode = config.FEC.AdaptiveMode
		if config.FEC.MaxRedundancy > 0 {
			fecConfig.MaxRedundancy = config.FEC.MaxRedundancy
		}
		if config.FEC.MinRedundancy > 0 {
			fecConfig.MinRedundancy = config.FEC.MinRedundancy
		}
	}

	k.fecHandler = internal.NewFECHandler(fecConfig)
	log.Println("FEC handler initialized")
}

// initializeNGSocketListener initializes the NG protocol socket listener
func (k *KarlServer) initializeNGSocketListener() error {
	k.mu.RLock()
	config := k.config
	k.mu.RUnlock()

	if config.NGProtocol == nil || !config.NGProtocol.Enabled {
		log.Println("NG protocol disabled in configuration")
		return nil
	}

	k.mu.RLock()
	hepExporter := k.hepExporter
	k.mu.RUnlock()

	k.ngListener = internal.NewNGSocketListener(config, k.sessionRegistry)

	// Wire the proper commands/ handlers (offer, answer) which create real
	// CallLegs with UDP sockets and start MediaRelay for forwarding.
	offerHandler := commands.NewOfferHandler(k.sessionRegistry, config)
	answerHandler := commands.NewAnswerHandler(k.sessionRegistry, config)

	// Set up recording hook on answer handler if recording is configured
	if config.Recording != nil && config.Recording.Enabled {
		answerHandler.SetRecordingManager(k.recordingManager)
	}

	// Wire HEP/Homer RTCP export into the answer handler if configured
	if hepExporter != nil {
		answerHandler.SetHEPExporter(hepExporter)
	}

	deleteHandler := commands.NewDeleteHandler(k.sessionRegistry)

	// Subscription (SIPREC fork) handlers
	subHandler := commands.NewSubscriptionHandler(k.sessionRegistry, config)
	k.ngListener.RegisterHandler(ng.CmdSubscribeRequest, func(req *ng.NGRequest) (*ng.NGResponse, error) {
		return subHandler.HandleSubscribeRequest(req)
	})
	k.ngListener.RegisterHandler(ng.CmdSubscribeAnswer, func(req *ng.NGRequest) (*ng.NGResponse, error) {
		return subHandler.HandleSubscribeAnswer(req)
	})
	k.ngListener.RegisterHandler(ng.CmdUnsubscribe, func(req *ng.NGRequest) (*ng.NGResponse, error) {
		return subHandler.HandleUnsubscribe(req)
	})

	k.ngListener.RegisterHandler(ng.CmdOffer, func(req *ng.NGRequest) (*ng.NGResponse, error) {
		return offerHandler.Handle(req)
	})
	k.ngListener.RegisterHandler(ng.CmdAnswer, func(req *ng.NGRequest) (*ng.NGResponse, error) {
		return answerHandler.Handle(req)
	})
	k.ngListener.RegisterHandler(ng.CmdDelete, func(req *ng.NGRequest) (*ng.NGResponse, error) {
		return deleteHandler.Handle(req)
	})

	if err := k.ngListener.Start(); err != nil {
		return fmt.Errorf("failed to start NG socket listener: %w", err)
	}

	log.Println("NG socket listener initialized")
	return nil
}

// initializeRESTAPI initializes the REST API
func (k *KarlServer) initializeRESTAPI() error {
	k.mu.RLock()
	config := k.config
	k.mu.RUnlock()

	if config.API == nil || !config.API.Enabled {
		log.Println("REST API disabled in configuration")
		return nil
	}

	router := api.NewRouter(config, k.sessionRegistry)
	if err := router.Start(); err != nil {
		return fmt.Errorf("failed to start REST API: %w", err)
	}

	log.Println("REST API initialized")
	return nil
}

// initializeRecording initializes the recording system
func (k *KarlServer) initializeRecording() error {
	k.mu.RLock()
	config := k.config
	k.mu.RUnlock()

	if config.Recording == nil || !config.Recording.Enabled {
		log.Println("Recording disabled in configuration")
		return nil
	}

	recConfig := &recording.RecordingConfig{
		BasePath:      config.Recording.BasePath,
		Format:        recording.RecordingFormat(config.Recording.Format),
		Mode:          recording.RecordingMode(config.Recording.Mode),
		SampleRate:    config.Recording.SampleRate,
		BitsPerSample: config.Recording.BitsPerSample,
		MaxFileSize:   config.Recording.MaxFileSize,
		RetentionDays: config.Recording.RetentionDays,
	}

	manager := recording.NewManager(recConfig)
	if err := manager.Start(); err != nil {
		return fmt.Errorf("failed to start recording manager: %w", err)
	}

	k.recordingManager = manager
	log.Println("Recording system initialized")
	return nil
}

// initializeSIPREC creates the SIPREC recorder and wires it into the NG socket listener
func (k *KarlServer) initializeSIPREC() {
	k.mu.RLock()
	config := k.config
	k.mu.RUnlock()

	if config == nil || config.Recording == nil || !config.Recording.Enabled {
		log.Println("SIPREC disabled in configuration")
		return
	}

	k.siprecRecorder = internal.NewSIPRECRecorder(&internal.RecordingConfig{
		Enabled:       config.Recording.Enabled,
		BasePath:      config.Recording.BasePath,
		Format:        config.Recording.Format,
		Mode:          config.Recording.Mode,
		SampleRate:    config.Recording.SampleRate,
		BitsPerSample: config.Recording.BitsPerSample,
		MaxFileSize:   config.Recording.MaxFileSize,
		RetentionDays: config.Recording.RetentionDays,
	})

	k.mu.RLock()
	ngListener := k.ngListener
	k.mu.RUnlock()
	if ngListener != nil {
		ngListener.SetSIPRECRecorder(k.siprecRecorder)
	}

	log.Println("SIPREC recorder initialized")
}

// initializeDatabases initializes database connections
func (k *KarlServer) initializeDatabases() error {
	k.mu.RLock()
	config := k.config
	k.mu.RUnlock()

	if config == nil {
		return fmt.Errorf("❌ Configuration not loaded")
	}

	// Initialize MySQL if DSN is provided
	if config.Database.MySQLDSN != "" {
		db, err := internal.NewRTPDatabase(config.Database.MySQLDSN)
		if err != nil {
			return fmt.Errorf("❌ Failed to initialize MySQL: %w", err)
		}
		k.database = db
	} else {
		log.Println("⚠️ MySQL database connection disabled (no DSN provided)")
	}

	// Initialize Redis if enabled
	if config.Database.RedisEnabled {
		redisCache := internal.NewRTPRedisCache(config) // Pass entire `config` struct
		if redisCache != nil {
			k.redisCache = redisCache
			log.Println("✅ Redis initialized successfully")

			// Start Redis maintenance routines
			go k.redisCache.AutoCleanupExpiredSessions(
				time.Duration(config.Database.RedisCleanupInterval) * time.Second,
			)
			go k.redisCache.CheckRedisHealth(30 * time.Second)
		}
	}

	return nil
}

// startAPIServer initializes and starts the HTTP API server
func (k *KarlServer) initializeAPIServer() {
	// Skip API server initialization here, it's already started in loadConfig
	log.Println("✅ API server already initialized")
}

// startUnixSocketListener initializes and starts the Unix socket listener
func (k *KarlServer) initializeUnixSocketListener() {
	// Skip Unix socket listener initialization here, it's already started in loadConfig
	log.Println("✅ Unix socket listener already initialized")
}



// startSIPRegistration starts periodic SIP proxy registration
func (k *KarlServer) startSIPRegistration() {
	k.mu.RLock()
	config := k.config
	k.mu.RUnlock()

	interval := 30 * time.Second
	if config.Integration.KeepAliveInterval > 0 {
		interval = time.Duration(config.Integration.KeepAliveInterval) * time.Second
	}

	// Use the new context-aware registration service
	// Register with OpenSIPS
	if config.Integration.OpenSIPSIp != "" && config.Integration.OpenSIPSPort > 0 {
		k.AddWorker() // Track this in the waitgroup
		go func() {
			defer k.WorkerDone()
			internal.StartRegistrationService(
				k.ctx,
				config.Integration.OpenSIPSIp,
				config.Integration.OpenSIPSPort,
				interval,
			)
		}()
		log.Printf("✅ OpenSIPS registration service started for %s:%d",
			config.Integration.OpenSIPSIp,
			config.Integration.OpenSIPSPort)
	}

	// Register with Kamailio
	if config.Integration.KamailioIp != "" && config.Integration.KamailioPort > 0 {
		k.AddWorker() // Track this in the waitgroup
		go func() {
			defer k.WorkerDone()
			internal.StartRegistrationService(
				k.ctx,
				config.Integration.KamailioIp,
				config.Integration.KamailioPort,
				interval,
			)
		}()
		log.Printf("✅ Kamailio registration service started for %s:%d",
			config.Integration.KamailioIp,
			config.Integration.KamailioPort)
	}

	log.Println("✅ SIP registration services started")
}
