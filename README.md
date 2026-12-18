# Discord Music Bot

A lightweight Discord bot for streaming audio to voice channels in private servers. This is a personal project built for fun and learning - not intended as a commercial product or service.

## About

A simple bot implementation for playing audio in Discord voice channels using [yt-dlp](https://github.com/yt-dlp/yt-dlp).

## Prerequisites

1. **Go 1.24+** - Go programming language runtime

   - Download from [golang.org](https://golang.org/dl/)
   - Verify installation with: `go version`

2. **yt-dlp** - Media download utility

   - Install from [yt-dlp/yt-dlp](https://github.com/yt-dlp/yt-dlp)
   - Verify installation with: `yt-dlp --version`

3. **FFmpeg** - Audio processing

   - Install from [ffmpeg.org](https://ffmpeg.org/download.html) or via package manager
   - Verify installation with: `ffmpeg -version`

4. **Docker** (optional) - Containerization tool

   - Install from [Docker](https://docs.docker.com/get-docker/)
   - Verify installation with: `docker --version`

## Discord Setup

1. Create a new application in the [Discord Developer Portal](https://discord.com/developers/applications)

2. Create a bot for your application
   - Documentation: [Discord Bot](https://discord.com/developers/docs/interactions/application-commands#registering-a-command)

## Setup

1. Clone this repository:

   ```bash
   git clone https://github.com/benminer/discord-audio-streamer.git
   cd discord-audio-streamer
   ```

2. Create a `.env` file with the required parameters:

   ```bash
   # Required
   DISCORD_BOT_TOKEN=your_bot_token
   DISCORD_APP_ID=your_app_id
   YOUTUBE_API_KEY=your_youtube_api_key

   # Optional - YouTube playlist limit
   YOUTUBE_PLAYLIST_LIMIT=15

   # Optional - Spotify integration
   SPOTIFY_ENABLED=false
   SPOTIFY_CLIENT_ID=your_spotify_client_id
   SPOTIFY_CLIENT_SECRET=your_spotify_client_secret
   SPOTIFY_PLAYLIST_LIMIT=10

   # Optional - Gemini AI
   GEMINI_ENABLED=false
   GEMINI_API_KEY=your_gemini_api_key
   GEMINI_MODEL=gemini-3.5-flash-lite
   GEMINI_TTS_MODEL=gemini-3.1-flash-tts-preview

   # Optional - Idle timeout (minutes before disconnecting from empty channel)
   IDLE_TIMEOUT_MINUTES=20

   # Optional - Audio bitrate (in bps, default: 128000)
   # Range: 8000-512000 (8 kbps to 512 kbps)
   # Recommended values:
   #   64000 (64 kbps) - Very stable, slight quality trade-off
   #   96000 (96 kbps) - Good balance of quality and stability
   #   128000 (128 kbps) - Default, maximum for regular voice channels
   #   384000 (384 kbps) - Maximum for stage channels (requires boost)
   AUDIO_BITRATE=128000

   # Optional - Cloudflare Tunnel public URL (used to register Discord interactions endpoint)
   CLOUDFLARE_TUNNEL_URL=https://beatbot.yourdomain.com

   # Optional - Sentry error tracking
   SENTRY_DSN=your_sentry_dsn
   ```

## Build and Run

1. Install dependencies:

   ```bash
   go mod download
   ```

2. Build the project:

   ```bash
   go build -o discord-bot
   ```

3. Run the bot:
   ```bash
   ./discord-bot
   ```

## Docker

1.  Build the Docker image:

    ```bash
    docker build -t discord-music-bot:latest ./
    ```

    **Note for Apple Silicon users:** You may need to use `docker buildx` to build an image compatible with your architecture:

    ```bash
    docker buildx build --platform linux/amd64 -t discord-music-bot:latest .
    ```

2.  Run the Docker container:

    ```bash
    docker run -d --name discord-music-bot \
      --restart always \
      --memory="1g" \
      --memory-reservation="512m" \
      --memory-swap="2g" \
      --cpus="2" \
      --cpu-shares="2048" \
      -e DISCORD_APP_ID=$DISCORD_APP_ID \
      -e DISCORD_PUBLIC_KEY=$DISCORD_PUBLIC_KEY \
      -e DISCORD_BOT_TOKEN=$DISCORD_BOT_TOKEN \
      -e ENFORCE_VOICE_CHANNEL=$ENFORCE_VOICE_CHANNEL \
      -e YOUTUBE_API_KEY=$YOUTUBE_API_KEY \
      -e GEMINI_API_KEY=$GEMINI_API_KEY \
      -e GEMINI_ENABLED=$GEMINI_ENABLED \
      -e GEMINI_TTS_MODEL=$GEMINI_TTS_MODEL \
      -e SPOTIFY_CLIENT_ID=$SPOTIFY_CLIENT_ID \
      -e SPOTIFY_CLIENT_SECRET=$SPOTIFY_CLIENT_SECRET \
      -e SPOTIFY_ENABLED=$SPOTIFY_ENABLED \
      -e IDLE_TIMEOUT_MINUTES=$IDLE_TIMEOUT_MINUTES \
      -e AUDIO_BITRATE=$AUDIO_BITRATE \
      -e SENTRY_DSN=$SENTRY_DSN \
      discord-music-bot:latest
    ```

    Recommended: at least 1GB memory with 2GB swap, since songs are buffered in memory during playback.

## Cloudflare Tunnel Setup

The bot exposes an HTTP server on port 8080 for Discord interactions. In production, a Cloudflare Tunnel is used to route traffic from a public URL (e.g. `https://beatbot.yourdomain.com`) to `localhost:8080` without opening firewall ports.

### Prerequisites

Install `cloudflared`:

```bash
# macOS
brew install cloudflare/cloudflare/cloudflared

# Linux
curl -L https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-amd64 -o /usr/local/bin/cloudflared
chmod +x /usr/local/bin/cloudflared
```

### One-Time Setup

1. **Authenticate** with your Cloudflare account:

   ```bash
   cloudflared tunnel login
   ```

2. **Create a named tunnel:**

   ```bash
   cloudflared tunnel create beatbot
   ```

   This outputs a tunnel ID — note it down.

3. **Create a config file** at `~/.cloudflared/beatbot.yml`:

   ```yaml
   tunnel: <your-tunnel-id>
   credentials-file: /Users/<you>/.cloudflared/<tunnel-id>.json

   ingress:
     - hostname: beatbot.yourdomain.com
       service: http://localhost:8080
     - service: http_status:404
   ```

4. **Create a DNS route** (maps your hostname to the tunnel):

   ```bash
   cloudflared tunnel route dns beatbot beatbot.yourdomain.com
   ```

5. **Set the env var** in your `.env`:

   ```bash
   CLOUDFLARE_TUNNEL_URL=https://beatbot.yourdomain.com
   ```

   This is used by the bot to register its interaction endpoint with Discord.

### Running the Tunnel

Start manually:

```bash
cloudflared tunnel --config ~/.cloudflared/beatbot.yml run beatbot
```

Or use `docker-restart.sh`, which starts the container and the tunnel automatically:

```bash
./docker-restart.sh
# With image rebuild:
./docker-restart.sh rebuild
```

The script waits for the bot to be healthy on `:8080` before starting the tunnel, so Discord interactions are only routed once the server is ready.

### Registering with Discord

Set the Interactions Endpoint URL in the [Discord Developer Portal](https://discord.com/developers/applications) to:

```
https://beatbot.yourdomain.com/interactions
```

## Optional Features

### YouTube Playlist Support

Queue entire YouTube playlists with a single command. Just paste a YouTube playlist URL.

- Default limit: 15 videos per playlist
- Set `YOUTUBE_PLAYLIST_LIMIT` to change (max 50)

### Spotify Integration

Parses Spotify track, playlist, and album URLs and searches YouTube for the corresponding songs.

- Get credentials from [Spotify Developer Dashboard](https://developer.spotify.com/dashboard)
- Set `SPOTIFY_ENABLED=true` and configure `SPOTIFY_CLIENT_ID` and `SPOTIFY_CLIENT_SECRET`
- Set `SPOTIFY_PLAYLIST_LIMIT` to change the default playlist limit (default 10, max 50)

### Gemini AI

Enables two things: text responses and live DJ voice announcements between songs.

**Text responses** — personality-driven replies for song queues, help messages, and idle disconnect farewells. Configured as a sassy, understated DJ persona.

**DJ voice announcements (TTS)** — the bot speaks between tracks directly in the voice channel. It announces what just played and what's coming up next, with natural phrasing and audio cues tailored to the moment (transitions, first song of the session, queue empty, radio mode start). Uses Gemini's TTS API to synthesize speech, then resamples from 24kHz mono to 48kHz stereo for Discord via FFmpeg.

- Get an API key from [Google AI Studio](https://makersuite.google.com/app/apikey)
- Set `GEMINI_ENABLED=true` and configure `GEMINI_API_KEY`
- Announcements are on by default when Gemini is enabled — toggle with `/announce` in Discord
- Use `/voices` to see available DJ voices, `/voice-demo` to preview one in your current voice channel
- Change the active voice with `/announce voice:<name>` — persisted per server
- Set `GEMINI_TTS_MODEL` to override the TTS model (default: `gemini-3.1-flash-tts-preview`)
- Set `GEMINI_MODEL` to override the text model (default: `gemini-3.5-flash-lite`)

## Development

This project was created for personal use in a private Discord server. While you're welcome to use and modify it, please note it's not maintained as a product or service.

## Acknowledgments

- [DiscordGo](https://github.com/bwmarrin/discordgo) - Go package for Discord bots (uses [MohmmedAshraf's fork](https://github.com/MohmmedAshraf/discordgo) with voice encryption fixes)
- [Opus](https://gopkg.in/hraban/opus.v2) - Go bindings for the Opus audio codec

## License

MIT License - See LICENSE file for details.
