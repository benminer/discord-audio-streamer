# Incident journal

The journal stores selected voice-recovery and frame-send failure events under the configured data directory. Frame failures record a fixed path category, numeric guild ID when known, and packed channel depth and capacity (`depth << 8 | capacity`, each clamped to 255). No URLs or raw error messages are recorded.

Writes are asynchronous and bounded; events can be lost on queue overflow, write failure, or abrupt termination. Files rotate at 1 MiB, retaining three archives. These events help diagnose future failures but cannot establish why an earlier disconnect occurred.
