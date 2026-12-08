package main

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/joho/godotenv"

	nested "github.com/antonfisher/nested-logrus-formatter"
	sentry "github.com/getsentry/sentry-go"
	sentrygin "github.com/getsentry/sentry-go/gin"
	log "github.com/sirupsen/logrus"

	appConfig "beatbot/config"
	"beatbot/controller"
	"beatbot/database"
	"beatbot/diagnostics"
	"beatbot/discord"
	"beatbot/gemini"
	"beatbot/handlers"
	"beatbot/pages"
	"beatbot/tts"
	"beatbot/youtube"
)

//go:embed web/index.html
var indexHTML []byte

//go:embed web/styles.css
var stylesCSS []byte

func main() {
	diagnostics.Default = diagnostics.New("/app/data")
	log.SetFormatter(&nested.Formatter{
		HideKeys:     true,
		TrimMessages: true,
	})
	log.SetOutput(os.Stdout)
	log.SetLevel(log.TraceLevel)

	if err := sentry.Init(sentry.ClientOptions{
		Dsn:              os.Getenv("SENTRY_DSN"),
		Environment:      os.Getenv("SENTRY_ENVIRONMENT"),
		TracesSampleRate: 1.0,
	}); err != nil {
		log.Fatalf("sentry.Init: %s", err)
	}

	defer sentry.Flush(2 * time.Second)

	if os.Getenv("RELEASE") == "false" || os.Getenv("RELEASE") == "" {
		if err := godotenv.Load(".env.dev"); err != nil {
			log.Fatalf("Warning: Error loading .env file: %v", err)
		}
	}

	appConfig.NewConfig()
	if err := run(context.Background()); err != nil {
		sentry.CaptureException(err)
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	db, err := database.New()
	if err != nil {
		log.Warnf("Failed to initialize database (continuing without persistence): %v", err)
	} else {
		defer db.Close()
	}

	// Initialize the Gemini client once at startup (no-op when disabled).
	if err := gemini.Init(); err != nil {
		log.Warnf("Failed to initialize Gemini client (AI features disabled): %v", err)
	}

	// Initialize TTS provider (uses Gemini client if provider=gemini).
	if err := tts.Init(); err != nil {
		log.Warnf("Failed to initialize TTS provider (voice announcements disabled): %v", err)
	}

	controller, err := controller.NewController(db)
	if err != nil {
		sentry.CaptureException(err)
		log.Fatalf("Error creating controller: %v", err)
		return err
	}

	// Manager is stateless (holds only config strings + shared controller pointer).
	// Construct once and reuse across requests instead of allocating per-request.
	manager := handlers.NewManager(os.Getenv("DISCORD_APP_ID"), controller)

	router := gin.New()

	// Add recovery middleware
	router.Use(gin.Recovery())

	// Add custom logger that skips /health endpoint
	router.Use(gin.LoggerWithConfig(gin.LoggerConfig{
		SkipPaths: []string{"/health"},
	}))

	router.Use(sentrygin.New(sentrygin.Options{}))

	router.GET("/health", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"status": "ok",
		})
	})

	router.GET("/api/stats", func(c *gin.Context) {
		sessions := controller.GetActiveSessions()
		var topSongs []database.MostPlayedRecord
		if db != nil {
			records, err := db.GetGlobalMostPlayed(10)
			if err != nil {
				log.Warnf("Failed to get global most played: %v", err)
			} else {
				topSongs = records
			}
		}
		c.JSON(http.StatusOK, gin.H{
			"sessions":  sessions,
			"top_songs": topSongs,
		})
	})

	router.GET("/", func(c *gin.Context) {
		c.Header("Content-Type", "text/html")
		c.String(http.StatusOK, string(indexHTML))
	})

	router.GET("/styles.css", func(c *gin.Context) {
		c.Header("Content-Type", "text/css")
		c.String(http.StatusOK, string(stylesCSS))
	})

	router.GET("/privacy", func(c *gin.Context) {
		content, err := os.ReadFile("./files/privacy.txt")
		if err != nil {
			c.String(http.StatusInternalServerError, "Error reading privacy policy")
			return
		}

		c.Header("Content-Type", "text/html")
		c.String(http.StatusOK, fmt.Sprintf(pages.PrivacyPolicy, content))
	})
	router.GET("/terms-of-service", func(c *gin.Context) {
		content, err := os.ReadFile("./files/tos.txt")
		if err != nil {
			log.Errorf("Error reading terms of service: %v", err)
			c.String(http.StatusInternalServerError, "Error reading terms of service")
			return
		}

		c.Header("Content-Type", "text/html")
		c.String(http.StatusOK, fmt.Sprintf(pages.TermsOfService, content))
	})

	router.GET("/youtube/test", func(c *gin.Context) {
		output, err := youtube.TestYoutubeDlpWithOutput()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to test yt-dlp"})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"output": output,
		})
	})

	router.GET("/youtube/search", func(c *gin.Context) {
		query := c.Query("query")
		videos := youtube.Query(c.Request.Context(), query)

		stream, err := youtube.GetVideoStream(c.Request.Context(), videos[0])
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get video stream"})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"stream": stream.StreamURL,
		})
	})

	if os.Getenv("RELEASE") == "false" || os.Getenv("RELEASE") == "" {
		router.POST("/gemini/rude", func(c *gin.Context) {
			bodyBytes, err := io.ReadAll(c.Request.Body)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to read body"})
				return
			}
			prompt := string(bodyBytes)
			response := gemini.GenerateResponse(c.Request.Context(), prompt)
			c.JSON(http.StatusOK, gin.H{
				"response": response,
			})
		})

		router.POST("/gemini/helpful", func(c *gin.Context) {
			bodyBytes, err := io.ReadAll(c.Request.Body)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to read body"})
				return
			}
			prompt := string(bodyBytes)
			response := gemini.GenerateHelpfulResponse(c.Request.Context(), prompt)
			c.JSON(http.StatusOK, gin.H{
				"response": response,
			})
		})
	}

	router.POST("/discord/webhook", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"message": "pong",
		})
	})

	router.GET("/discord/:guildId/members/:userId", func(c *gin.Context) {
		guildId := c.Param("guildId")
		userId := c.Param("userId")
		discord.GetMemberVoiceState(&userId, &guildId)
		c.JSON(http.StatusOK, gin.H{
			"ok": true,
		})
	})

	registerDiscordInteractionRoute(router, manager)

	port := appConfig.Config.Options.Port
	if port == "" {
		port = "8080"
	}

	if appConfig.Config.Tunnel.IsCloudflare() {
		log.Infof("Using Cloudflare Tunnel at %s", appConfig.Config.Tunnel.CloudflareTunnelURL)
		router.SetTrustedProxies([]string{"127.0.0.1", "localhost"})
		log.Infof("Starting server on :%s (Cloudflare tunnel handles external traffic)", port)
		return router.Run(":" + port)
	}

	router.SetTrustedProxies([]string{"127.0.0.1", "localhost"})

	log.Infof("Starting server on :%s", port)
	return router.Run(":" + port)
}

func registerDiscordInteractionRoute(router *gin.Engine, manager *handlers.Manager) {
	router.POST("/discord/interactions", func(c *gin.Context) {
		signature := c.GetHeader("X-Signature-Ed25519")
		timestamp := c.GetHeader("X-Signature-Timestamp")

		var bodyBytes []byte
		bodyBytes, err := c.GetRawData()
		if err != nil {
			log.Errorf("Error reading body: %v", err)
			c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to read body"})
			return
		}

		if !manager.VerifyDiscordRequest(signature, timestamp, bodyBytes) {
			sentry.CaptureMessage("Invalid request signature")
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid request signature"})
			return
		}

		interaction, err := manager.ParseInteraction(bodyBytes)
		if err != nil {
			log.Errorf("Error parsing interaction: %v", err)
			c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to parse interaction"})
			return
		}

		if interaction.Type == 1 {
			c.JSON(http.StatusOK, gin.H{
				"type": 1,
			})
			return
		}

		response := manager.HandleInteraction(interaction)
		c.JSON(http.StatusOK, response)
	})
}
