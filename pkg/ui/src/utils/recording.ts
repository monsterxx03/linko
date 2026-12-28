export interface RecordingMeta {
  type: "meta";
  version: number;
  started_at: string;
  masked: boolean;
}

export type RecordingChannel = "traffic" | "llm";

export interface RecordedEvent {
  type: "event";
  offset_ms: number;
  channel: RecordingChannel;
  event: string;
  data: unknown;
}

export interface ParsedRecording {
  meta: RecordingMeta | null;
  events: RecordedEvent[];
  totalDurationMs: number;
}

export type PlaybackSpeed = 1 | 2 | 5 | 0; // 0 means instant replay

export interface RecordStatus {
  recording: boolean;
  event_count: number;
  started_at?: string;
  duration_ms: number;
  masked: boolean;
  has_file: boolean;
}

export interface InspectInfo {
  offline: boolean;
  filename: string;
  path?: string;
}

export function parseRecordingJSONL(
  text: string,
  options?: { allowEmpty?: boolean },
): ParsedRecording {
  const lines = text.split(/\r?\n/);
  let meta: RecordingMeta | null = null;
  const events: RecordedEvent[] = [];

  for (const rawLine of lines) {
    const trimmed = rawLine.trim();
    if (!trimmed) continue;

    let parsed: unknown;
    try {
      parsed = JSON.parse(trimmed);
    } catch {
      continue;
    }

    if (!parsed || typeof parsed !== "object") continue;
    const obj = parsed as Record<string, unknown>;

    if (obj.type === "meta") {
      meta = obj as unknown as RecordingMeta;
    } else if (obj.type === "event" && (obj.channel === "traffic" || obj.channel === "llm")) {
      const offsetMs = typeof obj.offset_ms === "number" && obj.offset_ms >= 0 ? obj.offset_ms : 0;
      const eventName = typeof obj.event === "string" ? obj.event : "traffic";
      events.push({
        type: "event",
        offset_ms: offsetMs,
        channel: obj.channel,
        event: eventName,
        data: obj.data,
      });
    }
  }

  if (events.length === 0 && !options?.allowEmpty) {
    throw new Error("No valid recorded events found in file");
  }

  events.sort((a, b) => a.offset_ms - b.offset_ms);
  const totalDurationMs = events[events.length - 1]?.offset_ms ?? 0;

  return { meta, events, totalDurationMs };
}

export function formatPlaybackTime(ms: number): string {
  const clamped = Math.max(0, ms);
  const totalSeconds = Math.floor(clamped / 1000);
  const minutes = Math.floor(totalSeconds / 60);
  const seconds = totalSeconds % 60;
  const tenths = Math.floor((clamped % 1000) / 100);
  return `${String(minutes).padStart(2, "0")}:${String(seconds).padStart(2, "0")}.${tenths}`;
}

export async function fetchInspectInfo(): Promise<InspectInfo | null> {
  try {
    const res = await fetch("/api/inspect/info");
    if (!res.ok) {
      return null;
    }
    const data = (await res.json()) as InspectInfo;
    return data?.offline ? data : null;
  } catch {
    return null;
  }
}

export async function fetchInspectRecording(): Promise<string> {
  const res = await fetch("/api/inspect/recording");
  if (!res.ok) {
    throw new Error(`Failed to load recording (${res.status})`);
  }
  return res.text();
}

export async function fetchRecordStatus(): Promise<RecordStatus> {
  const res = await fetch("/api/record/status");
  if (!res.ok) {
    throw new Error(`Failed to fetch recording status (${res.status})`);
  }
  return res.json() as Promise<RecordStatus>;
}

export async function startServerRecording(masked: boolean = true): Promise<RecordStatus> {
  const res = await fetch("/api/record/start", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ masked }),
  });
  if (!res.ok) {
    throw new Error(`Failed to start recording (${res.status})`);
  }
  return res.json() as Promise<RecordStatus>;
}

export async function stopServerRecording(): Promise<RecordStatus> {
  const res = await fetch("/api/record/stop", { method: "POST" });
  if (!res.ok) {
    throw new Error(`Failed to stop recording (${res.status})`);
  }
  return res.json() as Promise<RecordStatus>;
}

export async function downloadServerRecording(): Promise<void> {
  const res = await fetch("/api/record/download");
  if (!res.ok) {
    throw new Error(`Failed to download recording (${res.status})`);
  }
  const disposition = res.headers.get("Content-Disposition") || "";
  const match = disposition.match(/filename="([^"]+)"/);
  const filename = match?.[1] || `linko-recording-${Date.now()}.linko.jsonl`;

  const blob = await res.blob();
  const url = URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = filename;
  document.body.appendChild(link);
  link.click();
  link.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}
