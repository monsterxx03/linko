import React, {
  createContext,
  useContext,
  useEffect,
  useState,
  useMemo,
  useCallback,
  useRef,
} from "react";
import {
  fetchInspectInfo,
  fetchInspectRecording,
  parseRecordingJSONL,
  type ParsedRecording,
  type PlaybackSpeed,
  type RecordedEvent,
} from "../utils/recording";

// Traffic Event types
export interface TrafficEvent {
  id: string;
  timestamp: number;
  hostname?: string;
  direction?: string;
  connection_id?: string;
  request_id?: string;
  request?: {
    method?: string;
    url?: string;
    headers?: Record<string, string>;
    body?: string;
    content_type?: string;
  };
  response?: {
    status_code?: number;
    status?: string;
    headers?: Record<string, string>;
    body?: string;
    content_type?: string;
    latency?: number;
  };
}

// LLM Event types
export type MessageRole = "user" | "assistant" | "system" | "tool";

export interface LLMMessage {
  role: MessageRole;
  content: string[];
  name?: string;
  tool_calls?: ToolCall[];
  tool_results?: Array<{
    tool_use_id: string;
    content: string;
  }>;
  system?: string[];
  tools?: ToolDef[];
  thinking?: string;
}

export interface ToolDef {
  name: string;
  description?: string;
  input_schema: Record<string, unknown>;
}

export interface ToolCall {
  id: string;
  type: string;
  function: {
    name: string;
    arguments: string;
  };
}

export interface LLMMessageEvent {
  id: string;
  timestamp: string;
  conversation_id: string;
  request_id?: string;
  message: LLMMessage;
  token_count?: number;
  total_tokens?: number;
  model?: string;
}

export interface LLMTokenEvent {
  id: string;
  conversation_id: string;
  delta: string;
  thinking?: string;
  tool_data?: string;
  tool_name?: string;
  tool_id?: string;
  is_complete: boolean;
  stop_reason?: string;
}

export interface ConversationUpdateEvent {
  id: string;
  timestamp: string;
  conversation_id: string;
  status: "streaming" | "complete" | "error";
  message_count: number;
  total_tokens: number;
  duration_ms: number;
  model?: string;
}

// Simple observable for store snapshots
type Subscriber<T> = (value: T) => void;

class StoreObservable<T> {
  private subscribers: Set<Subscriber<T>> = new Set();
  private currentValue: T;

  constructor(initialValue: T) {
    this.currentValue = initialValue;
  }

  subscribe(callback: Subscriber<T>): () => void {
    this.subscribers.add(callback);
    callback(this.currentValue);
    return () => this.subscribers.delete(callback);
  }

  emit(value: T): void {
    this.currentValue = value;
    this.subscribers.forEach((callback) => callback(value));
  }
}

type SSEStatusHandler = (connected: boolean, error: string | null) => void;

// Single SSE connection that dispatches typed server events directly
class SharedSSEConnection {
  private eventSource: EventSource | null = null;
  private url: string = "";
  private eventHandlers: Map<string, (data: unknown) => void> = new Map();
  private onStatusChange?: SSEStatusHandler;
  private reconnectTimeout: ReturnType<typeof setTimeout> | null = null;

  connect(
    url: string,
    eventHandlers: Record<string, (data: unknown) => void>,
    onStatusChange?: SSEStatusHandler,
  ): void {
    this.url = url;
    this.eventHandlers = new Map(Object.entries(eventHandlers));
    this.onStatusChange = onStatusChange;

    if (this.reconnectTimeout) {
      clearTimeout(this.reconnectTimeout);
      this.reconnectTimeout = null;
    }
    if (this.eventSource) {
      this.eventSource.close();
    }

    const es = new EventSource(url);
    this.eventSource = es;
    this.onStatusChange?.(false, null);

    es.addEventListener("welcome", () => {
      this.onStatusChange?.(true, null);
    });

    this.eventHandlers.forEach((handler, eventName) => {
      es.addEventListener(eventName, (event) => {
        try {
          handler(JSON.parse(event.data));
        } catch (e) {
          console.error(`Failed to parse ${eventName} event:`, e);
        }
      });
    });

    es.addEventListener("error", () => {
      const closed = es.readyState === EventSource.CLOSED;
      this.onStatusChange?.(false, closed ? "SSE connection closed" : null);
      if (closed) {
        this.scheduleReconnect();
      }
    });
  }

  reconnect(): void {
    if (!this.url) return;
    this.connect(
      this.url,
      Object.fromEntries(this.eventHandlers),
      this.onStatusChange,
    );
  }

  private scheduleReconnect(): void {
    if (this.reconnectTimeout) return;
    this.reconnectTimeout = setTimeout(() => {
      this.reconnectTimeout = null;
      this.reconnect();
    }, 3000);
  }

  disconnect(): void {
    if (this.reconnectTimeout) {
      clearTimeout(this.reconnectTimeout);
      this.reconnectTimeout = null;
    }
    if (this.eventSource) {
      this.eventSource.close();
      this.eventSource = null;
      this.onStatusChange?.(false, null);
    }
  }
}

function scheduleCoalesced(fn: () => void): { cancel: () => void } {
  if (typeof requestAnimationFrame === "function") {
    const id = requestAnimationFrame(fn);
    return { cancel: () => cancelAnimationFrame(id) };
  }
  const id = setTimeout(fn, 16);
  return { cancel: () => clearTimeout(id) };
}

// Traffic event storage with coalesced observable
class TrafficEventStore {
  private eventsMap: Map<string, TrafficEvent> = new Map();
  private order: string[] = [];
  private maxEvents: number;
  private allEvents$: StoreObservable<TrafficEvent[]>;
  private pendingFlush: { cancel: () => void } | null = null;

  constructor(maxEvents: number = 2000) {
    this.maxEvents = maxEvents;
    this.allEvents$ = new StoreObservable<TrafficEvent[]>([]);
  }

  get allEventsObservable(): StoreObservable<TrafficEvent[]> {
    return this.allEvents$;
  }

  private getAll(): TrafficEvent[] {
    return this.order
      .map((id) => this.eventsMap.get(id))
      .filter((e): e is TrafficEvent => e !== undefined);
  }

  private scheduleFlush(): void {
    if (this.pendingFlush) return;
    this.pendingFlush = scheduleCoalesced(() => {
      this.pendingFlush = null;
      this.allEvents$.emit(this.getAll());
    });
  }

  addEvent(event: TrafficEvent): void {
    const eventId = event.id;
    if (!eventId) return;

    const existing = this.eventsMap.get(eventId);
    const mergedEvent: TrafficEvent = existing
      ? {
          ...existing,
          ...event,
          request: { ...existing.request, ...event.request },
          response: { ...existing.response, ...event.response },
        }
      : event;

    this.eventsMap.set(eventId, mergedEvent);

    if (!existing) {
      this.order.unshift(eventId);
      if (this.order.length > this.maxEvents) {
        const removedId = this.order.pop();
        if (removedId) {
          this.eventsMap.delete(removedId);
        }
      }
    }

    this.scheduleFlush();
  }

  clear(): void {
    if (this.pendingFlush) {
      this.pendingFlush.cancel();
      this.pendingFlush = null;
    }
    this.eventsMap.clear();
    this.order = [];
    this.allEvents$.emit([]);
  }
}

// Conversation state types (needed for LLM store)
export interface Conversation {
  id: string;
  model?: string;
  status: "streaming" | "complete" | "error";
  messages: Message[];
  total_tokens: number;
  message_count?: number;
  started_at: number;
  ended_at?: number;
  last_updated: number;
}

export interface Message {
  id: string;
  request_id?: string;
  role: MessageRole;
  content: string[];
  tool_calls?: ToolCall[];
  streaming_tool_calls?: StreamingToolCall[];
  tool_results?: Array<{
    tool_use_id: string;
    content: string;
  }>;
  tokens?: number;
  timestamp: number;
  is_streaming?: boolean;
  system_prompts?: string[];
  tools?: ToolDef[];
  thinking?: string;
}

interface StreamingToolCall {
  id?: string;
  name?: string;
  arguments: string;
}

// LLM Conversation store with coalesced observable
class LLMConversationStore {
  private conversationsMap: Map<string, Conversation> = new Map();
  private maxConversations: number;
  private observable: StoreObservable<Conversation[]>;
  private pendingFlush: { cancel: () => void } | null = null;

  constructor(maxConversations: number = 50) {
    this.maxConversations = maxConversations;
    this.observable = new StoreObservable<Conversation[]>([]);
  }

  get conversationsObservable(): StoreObservable<Conversation[]> {
    return this.observable;
  }

  private getAll(): Conversation[] {
    return Array.from(this.conversationsMap.values())
      .sort((a, b) => b.started_at - a.started_at)
      .slice(0, this.maxConversations);
  }

  private getOrCreate(conversationId: string): Conversation {
    const existing = this.conversationsMap.get(conversationId);
    if (existing) return existing;

    const newConversation: Conversation = {
      id: conversationId,
      status: "streaming",
      messages: [],
      total_tokens: 0,
      started_at: Date.now(),
      last_updated: Date.now(),
    };
    this.conversationsMap.set(conversationId, newConversation);
    return newConversation;
  }

  private scheduleFlush(): void {
    if (this.pendingFlush) return;
    this.pendingFlush = scheduleCoalesced(() => {
      this.pendingFlush = null;
      this.observable.emit(this.getAll());
    });
  }

  private updateConversation(
    conversationId: string,
    update: Partial<Conversation>,
  ): void {
    const conv = this.getOrCreate(conversationId);
    this.conversationsMap.set(conversationId, {
      ...conv,
      ...update,
      last_updated: Date.now(),
    });
    this.scheduleFlush();
  }

  handleMessage(event: LLMMessageEvent): void {
    if (!event.conversation_id || !event.message) return;

    const conv = this.getOrCreate(event.conversation_id);
    const incoming = event.message;
    const newContent = incoming.content ?? [];
    const ts = new Date(event.timestamp).getTime();

    const messageIndex = conv.messages.findIndex((m) => m.id === event.id);
    if (messageIndex >= 0) {
      const msg = conv.messages[messageIndex];
      msg.role = incoming.role;
      if (event.request_id) {
        msg.request_id = event.request_id;
      }

      // 仅在有非空内容时更新，避免覆盖流式阶段累积的文本
      if (newContent.some((c) => c.trim() !== "")) {
        msg.content = newContent;
      }
      if (incoming.tool_calls && incoming.tool_calls.length > 0) {
        msg.tool_calls = incoming.tool_calls;
      }
      msg.tokens = event.token_count;
      msg.timestamp = ts;
      if (incoming.system && incoming.system.length > 0) {
        msg.system_prompts = incoming.system;
      }
      if (incoming.tools && incoming.tools.length > 0) {
        msg.tools = incoming.tools;
      }
      if (incoming.tool_results && incoming.tool_results.length > 0) {
        msg.tool_results = incoming.tool_results;
      }
      if (incoming.thinking && incoming.thinking.trim() !== "") {
        msg.thinking = incoming.thinking;
      }
    } else {
      conv.messages.push({
        id: event.id,
        request_id: event.request_id,
        role: incoming.role,
        content: newContent,
        tool_calls: incoming.tool_calls,
        tool_results: incoming.tool_results,
        tokens: event.token_count,
        timestamp: ts,
        system_prompts: incoming.system,
        tools: incoming.tools,
        thinking: incoming.thinking || "",
        streaming_tool_calls: [],
      });
    }

    this.updateConversation(event.conversation_id, {
      messages: [...conv.messages],
      ...(event.model ? { model: event.model } : {}),
      ...(event.total_tokens ? { total_tokens: event.total_tokens } : {}),
    });
  }

  handleToken(event: LLMTokenEvent): void {
    if (!event.conversation_id) return;

    const conv = this.conversationsMap.get(event.conversation_id);
    if (!conv) return;

    let msg = conv.messages.find((m) => m.id === event.id);
    if (!msg) {
      msg = {
        id: event.id,
        request_id: event.id,
        role: "assistant",
        content: [""],
        thinking: "",
        streaming_tool_calls: [],
        timestamp: Date.now(),
      };
      conv.messages.push(msg);
    }

    // Apply trailing delta/thinking/tool_data even when is_complete is true on
    // the same event.
    if (event.tool_name || event.tool_data || event.tool_id) {
      if (!msg.streaming_tool_calls) {
        msg.streaming_tool_calls = [];
      }
      let currentTool = event.tool_id
        ? msg.streaming_tool_calls.find((tc) => tc.id === event.tool_id)
        : msg.streaming_tool_calls[msg.streaming_tool_calls.length - 1];

      if (!currentTool && (event.tool_name || event.tool_id)) {
        currentTool = {
          id: event.tool_id,
          name: event.tool_name,
          arguments: "",
        };
        msg.streaming_tool_calls.push(currentTool);
      }
      if (event.tool_name && currentTool && !currentTool.name) {
        currentTool.name = event.tool_name;
      }
      if (event.tool_data && currentTool) {
        currentTool.arguments += event.tool_data;
      }
    } else if (event.delta) {
      const lastIndex = msg.content.length - 1;
      const newContent = [...msg.content];
      if (lastIndex >= 0) {
        newContent[lastIndex] = (newContent[lastIndex] || "") + event.delta;
      } else {
        newContent.push(event.delta);
      }
      msg.content = newContent;
    }

    if (event.thinking) {
      msg.thinking = (msg.thinking || "") + event.thinking;
    }

    if (event.is_complete) {
      if (msg.streaming_tool_calls && msg.streaming_tool_calls.length > 0) {
        msg.tool_calls = msg.streaming_tool_calls
          .filter((tc) => tc.id && tc.name)
          .map((tc) => ({
            id: tc.id!,
            type: "function" as const,
            function: { name: tc.name!, arguments: tc.arguments },
          }));
        msg.streaming_tool_calls = undefined;
      }
      msg.is_streaming = false;
      this.updateConversation(event.conversation_id, {
        status: "complete",
        ended_at: conv.ended_at ?? Date.now(),
        messages: [...conv.messages],
      });
    } else {
      msg.is_streaming = true;
      this.updateConversation(event.conversation_id, {
        ended_at: undefined,
        messages: [...conv.messages],
      });
    }
  }

  handleConversationUpdate(event: ConversationUpdateEvent): void {
    if (!event.conversation_id) return;
    const conv = this.getOrCreate(event.conversation_id);
    const endedAtUpdate =
      event.status === "streaming"
        ? { ended_at: undefined }
        : { ended_at: conv.ended_at ?? Date.now() };
    this.updateConversation(event.conversation_id, {
      status: event.status,
      message_count: event.message_count,
      ...endedAtUpdate,
      ...(event.total_tokens > 0 ? { total_tokens: event.total_tokens } : {}),
      ...(event.model ? { model: event.model } : {}),
    });
  }

  clear(): void {
    if (this.pendingFlush) {
      this.pendingFlush.cancel();
      this.pendingFlush = null;
    }
    this.conversationsMap.clear();
    this.observable.emit([]);
  }
}

export interface PlaybackState {
  active: boolean;
  filename: string;
  playing: boolean;
  speed: PlaybackSpeed;
  currentMs: number;
  totalMs: number;
  appliedEvents: number;
  totalEvents: number;
}

const INACTIVE_PLAYBACK: PlaybackState = {
  active: false,
  filename: "",
  playing: false,
  speed: 1,
  currentMs: 0,
  totalMs: 0,
  appliedEvents: 0,
  totalEvents: 0,
};

// SSE Context interface
interface SSEContextType {
  trafficAllEvents$: StoreObservable<TrafficEvent[]>;
  clearTraffic: () => void;
  reconnectTraffic: () => void;
  llmConversations$: StoreObservable<Conversation[]>;
  clearLLM: () => void;
  reconnectLLM: () => void;
  isTrafficConnected: boolean;
  trafficError: string | null;
  isLLMConnected: boolean;
  llmError: string | null;
  serverMode: "loading" | "live" | "offline";
  offlineMode: boolean;
  offlineError: string | null;
  playback: PlaybackState;
  startPlayback: (
    recording: ParsedRecording,
    filename: string,
    options?: { instant?: boolean },
  ) => void;
  togglePlayback: () => void;
  seekPlayback: (offsetMs: number) => void;
  setPlaybackSpeed: (speed: PlaybackSpeed) => void;
  exitPlayback: () => void;
}

const SSEContext = createContext<SSEContextType | null>(null);

interface SSEProviderProps {
  children: React.ReactNode;
}

export function SSEProvider({ children }: SSEProviderProps) {
  const [serverMode, setServerMode] = useState<"loading" | "live" | "offline">("loading");
  const [offlineError, setOfflineError] = useState<string | null>(null);
  const [isTrafficConnected, setIsTrafficConnected] = useState(false);
  const [trafficError, setTrafficError] = useState<string | null>(null);
  const [isLLMConnected, setIsLLMConnected] = useState(false);
  const [llmError, setLLMError] = useState<string | null>(null);
  const [playback, setPlayback] = useState<PlaybackState>(INACTIVE_PLAYBACK);

  const trafficStore = useMemo(() => new TrafficEventStore(2000), []);
  const trafficAllEvents$ = trafficStore.allEventsObservable;
  const clearTraffic = useCallback(() => trafficStore.clear(), [trafficStore]);

  const llmStore = useMemo(() => new LLMConversationStore(50), []);
  const llmConversations$ = llmStore.conversationsObservable;
  const clearLLM = useCallback(() => llmStore.clear(), [llmStore]);

  const trafficConnection = useMemo(() => new SharedSSEConnection(), []);
  const llmConnection = useMemo(() => new SharedSSEConnection(), []);

  const isPlaybackRef = useRef(false);
  const recordedEventsRef = useRef<RecordedEvent[]>([]);
  const cursorRef = useRef(0);
  const currentMsRef = useRef(0);
  const totalMsRef = useRef(0);
  const speedRef = useRef<PlaybackSpeed>(1);

  const applyRecordedEvent = useCallback(
    (ev: RecordedEvent) => {
      if (ev.channel === "traffic") {
        trafficStore.addEvent(ev.data as TrafficEvent);
        return;
      }
      if (ev.event === "llm_message") {
        llmStore.handleMessage(ev.data as LLMMessageEvent);
      } else if (ev.event === "llm_token") {
        llmStore.handleToken(ev.data as LLMTokenEvent);
      } else if (ev.event === "conversation") {
        llmStore.handleConversationUpdate(ev.data as ConversationUpdateEvent);
      }
    },
    [trafficStore, llmStore],
  );

  const applyEventsUpTo = useCallback(
    (targetMs: number, fromScratch: boolean) => {
      const events = recordedEventsRef.current;
      if (fromScratch) {
        trafficStore.clear();
        llmStore.clear();
        cursorRef.current = 0;
      }
      while (
        cursorRef.current < events.length &&
        events[cursorRef.current].offset_ms <= targetMs
      ) {
        applyRecordedEvent(events[cursorRef.current]);
        cursorRef.current += 1;
      }
      currentMsRef.current = targetMs;
    },
    [applyRecordedEvent, trafficStore, llmStore],
  );

  const reconnectTraffic = useCallback(() => {
    if (!isPlaybackRef.current) {
      trafficConnection.reconnect();
    }
  }, [trafficConnection]);

  const reconnectLLM = useCallback(() => {
    if (!isPlaybackRef.current) {
      llmConnection.reconnect();
    }
  }, [llmConnection]);

  // Connect to traffic SSE (live mode only)
  useEffect(() => {
    if (serverMode !== "live") return;
    trafficConnection.connect(
      "/api/mitm/traffic/sse",
      {
        traffic: (data: unknown) => {
          if (!isPlaybackRef.current) {
            trafficStore.addEvent(data as TrafficEvent);
          }
        },
      },
      (connected, error) => {
        setIsTrafficConnected(connected);
        setTrafficError(error);
      },
    );

    return () => trafficConnection.disconnect();
  }, [serverMode, trafficConnection, trafficStore]);

  // Connect to LLM conversation SSE (live mode only)
  useEffect(() => {
    if (serverMode !== "live") return;
    llmConnection.connect(
      "/api/llm/conversation/sse",
      {
        llm_message: (data: unknown) => {
          if (!isPlaybackRef.current) {
            llmStore.handleMessage(data as LLMMessageEvent);
          }
        },
        llm_token: (data: unknown) => {
          if (!isPlaybackRef.current) {
            llmStore.handleToken(data as LLMTokenEvent);
          }
        },
        conversation: (data: unknown) => {
          if (!isPlaybackRef.current) {
            llmStore.handleConversationUpdate(data as ConversationUpdateEvent);
          }
        },
      },
      (connected, error) => {
        setIsLLMConnected(connected);
        setLLMError(error);
      },
    );

    return () => llmConnection.disconnect();
  }, [serverMode, llmConnection, llmStore]);

  // Advance timeline playback while playing
  useEffect(() => {
    if (!playback.active || !playback.playing || playback.speed === 0) {
      return;
    }

    let lastTick = performance.now();
    const timer = setInterval(() => {
      const now = performance.now();
      const deltaWall = now - lastTick;
      lastTick = now;

      const totalMs = totalMsRef.current;
      const nextMs = Math.min(totalMs, currentMsRef.current + deltaWall * speedRef.current);
      applyEventsUpTo(nextMs, false);

      const applied = cursorRef.current;
      const totalEvents = recordedEventsRef.current.length;
      const done = applied >= totalEvents && nextMs >= totalMs;

      setPlayback((prev) => ({
        ...prev,
        currentMs: nextMs,
        appliedEvents: applied,
        playing: done ? false : prev.playing,
      }));
    }, 30);

    return () => clearInterval(timer);
  }, [playback.active, playback.playing, playback.speed, applyEventsUpTo]);

  const startPlayback = useCallback(
    (
      recording: ParsedRecording,
      filename: string,
      options?: { instant?: boolean },
    ) => {
      isPlaybackRef.current = true;
      trafficConnection.disconnect();
      llmConnection.disconnect();

      recordedEventsRef.current = recording.events;
      totalMsRef.current = recording.totalDurationMs;
      const totalEvents = recording.events.length;

      if (options?.instant) {
        speedRef.current = 0;
        applyEventsUpTo(recording.totalDurationMs, true);
        setPlayback({
          active: true,
          filename,
          playing: false,
          speed: 0,
          currentMs: recording.totalDurationMs,
          totalMs: recording.totalDurationMs,
          appliedEvents: cursorRef.current,
          totalEvents,
        });
        return;
      }

      speedRef.current = 1;
      applyEventsUpTo(0, true);
      const initialApplied = cursorRef.current;
      const doneAtStart = initialApplied >= totalEvents && recording.totalDurationMs === 0;

      setPlayback({
        active: true,
        filename,
        playing: !doneAtStart,
        speed: 1,
        currentMs: 0,
        totalMs: recording.totalDurationMs,
        appliedEvents: initialApplied,
        totalEvents,
      });
    },
    [trafficConnection, llmConnection, applyEventsUpTo],
  );

  // Detect read-only offline inspect mode on mount; if active, load the
  // recording immediately without opening live SSE streams.
  useEffect(() => {
    let cancelled = false;
    fetchInspectInfo()
      .then(async (info) => {
        if (cancelled) return;
        if (!info) {
          setServerMode("live");
          return;
        }
        setServerMode("offline");
        try {
          const text = await fetchInspectRecording();
          if (cancelled) return;
          const parsed = parseRecordingJSONL(text, { allowEmpty: true });
          startPlayback(parsed, info.filename, { instant: true });
        } catch (err) {
          if (!cancelled) {
            setOfflineError(err instanceof Error ? err.message : "Failed to load recording");
          }
        }
      })
      .catch(() => {
        if (!cancelled) {
          setServerMode("live");
        }
      });
    return () => {
      cancelled = true;
    };
  }, [startPlayback]);

  const seekPlayback = useCallback(
    (offsetMs: number) => {
      if (!isPlaybackRef.current) return;
      const clamped = Math.max(0, Math.min(totalMsRef.current, offsetMs));
      applyEventsUpTo(clamped, true);
      const applied = cursorRef.current;
      const totalEvents = recordedEventsRef.current.length;
      setPlayback((prev) => ({
        ...prev,
        currentMs: clamped,
        appliedEvents: applied,
        playing: applied >= totalEvents && clamped >= totalMsRef.current ? false : prev.playing,
      }));
    },
    [applyEventsUpTo],
  );

  const togglePlayback = useCallback(() => {
    if (!isPlaybackRef.current) return;
    setPlayback((prev) => {
      if (!prev.active) return prev;
      if (prev.playing) {
        return { ...prev, playing: false };
      }
      const atEnd = prev.appliedEvents >= prev.totalEvents && prev.currentMs >= prev.totalMs;
      if (atEnd) {
        applyEventsUpTo(0, true);
        const initialApplied = cursorRef.current;
        if (prev.speed === 0) {
          applyEventsUpTo(prev.totalMs, true);
          return {
            ...prev,
            currentMs: prev.totalMs,
            appliedEvents: cursorRef.current,
            playing: false,
          };
        }
        return {
          ...prev,
          currentMs: 0,
          appliedEvents: initialApplied,
          playing: true,
        };
      }
      return { ...prev, playing: true };
    });
  }, [applyEventsUpTo]);

  const setPlaybackSpeed = useCallback(
    (speed: PlaybackSpeed) => {
      if (!isPlaybackRef.current) return;
      speedRef.current = speed;
      if (speed === 0) {
        applyEventsUpTo(totalMsRef.current, true);
        setPlayback((prev) => ({
          ...prev,
          speed: 0,
          currentMs: totalMsRef.current,
          appliedEvents: cursorRef.current,
          playing: false,
        }));
        return;
      }
      setPlayback((prev) => ({ ...prev, speed }));
    },
    [applyEventsUpTo],
  );

  const exitPlayback = useCallback(() => {
    isPlaybackRef.current = false;
    recordedEventsRef.current = [];
    cursorRef.current = 0;
    currentMsRef.current = 0;
    totalMsRef.current = 0;
    speedRef.current = 1;
    setPlayback(INACTIVE_PLAYBACK);

    trafficStore.clear();
    llmStore.clear();
    trafficConnection.reconnect();
    llmConnection.reconnect();
  }, [trafficStore, llmStore, trafficConnection, llmConnection]);

  const value: SSEContextType = {
    trafficAllEvents$,
    clearTraffic,
    reconnectTraffic,
    llmConversations$,
    clearLLM,
    reconnectLLM,
    isTrafficConnected,
    trafficError,
    isLLMConnected,
    llmError,
    serverMode,
    offlineMode: serverMode === "offline",
    offlineError,
    playback,
    startPlayback,
    togglePlayback,
    seekPlayback,
    setPlaybackSpeed,
    exitPlayback,
  };

  return <SSEContext.Provider value={value}>{children}</SSEContext.Provider>;
}

export function useSSEContext(): SSEContextType {
  const context = useContext(SSEContext);
  if (!context) {
    throw new Error("useSSEContext must be used within SSEProvider");
  }
  return context;
}
