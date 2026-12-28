import { formatPlaybackTime, type PlaybackSpeed } from "../utils/recording";
import type { PlaybackState } from "../contexts/SSEContext";

const SPEEDS: Array<{ label: string; value: PlaybackSpeed }> = [
  { label: "1x", value: 1 },
  { label: "2x", value: 2 },
  { label: "5x", value: 5 },
  { label: "Instant", value: 0 },
];

export interface PlaybackBarProps {
  playback: PlaybackState;
  offlineMode?: boolean;
  onTogglePlay: () => void;
  onSeek: (offsetMs: number) => void;
  onSpeedChange: (speed: PlaybackSpeed) => void;
  onExit: () => void;
}

export function PlaybackBar({
  playback,
  offlineMode = false,
  onTogglePlay,
  onSeek,
  onSpeedChange,
  onExit,
}: PlaybackBarProps) {
  if (!playback.active) return null;

  const atEnd = playback.appliedEvents >= playback.totalEvents;
  const maxMs = Math.max(1, playback.totalMs);

  return (
    <div className="bg-amber-50 border-b border-amber-200 px-6 py-2.5 flex flex-wrap items-center justify-between gap-4 flex-shrink-0">
      <div className="flex items-center gap-3 min-w-0">
        <span className="px-2 py-0.5 text-xs font-semibold uppercase tracking-wide rounded bg-amber-200 text-amber-900">
          {offlineMode ? "Offline" : "Playback"}
        </span>
        <span className="text-sm font-medium text-bg-800 truncate max-w-[220px]" title={playback.filename}>
          {playback.filename}
        </span>
        <span className="text-xs text-bg-500">
          {playback.appliedEvents}/{playback.totalEvents} events
        </span>
      </div>

      <div className="flex items-center gap-3 flex-1 min-w-[260px] max-w-2xl">
        <button
          type="button"
          onClick={onTogglePlay}
          className="px-3 py-1 text-xs font-medium rounded-lg bg-white border border-amber-300 text-bg-800 hover:bg-amber-100 transition-colors shrink-0"
        >
          {playback.playing ? "Pause" : atEnd ? "Replay" : "Play"}
        </button>

        <input
          type="range"
          aria-label="Playback timeline"
          min={0}
          max={maxMs}
          value={Math.min(playback.currentMs, maxMs)}
          onChange={(e) => onSeek(Number(e.target.value))}
          className="flex-1 accent-amber-600 cursor-pointer"
        />

        <span className="text-xs font-mono text-bg-700 shrink-0">
          {formatPlaybackTime(playback.currentMs)} / {formatPlaybackTime(playback.totalMs)}
        </span>
      </div>

      <div className="flex items-center gap-2 shrink-0">
        <div className="flex items-center gap-1 bg-white border border-amber-200 rounded-lg p-0.5">
          {SPEEDS.map((opt) => (
            <button
              key={opt.label}
              type="button"
              onClick={() => onSpeedChange(opt.value)}
              className={`px-2 py-0.5 text-xs font-medium rounded transition-colors ${
                playback.speed === opt.value
                  ? "bg-amber-500 text-white"
                  : "text-bg-600 hover:bg-amber-100"
              }`}
            >
              {opt.label}
            </button>
          ))}
        </div>

        {!offlineMode && (
          <button
            type="button"
            onClick={onExit}
            className="px-3 py-1 text-xs font-medium rounded-lg bg-bg-800 text-white hover:bg-bg-700 transition-colors"
          >
            Exit Playback
          </button>
        )}
      </div>
    </div>
  );
}
