import { useState, useEffect, useRef, useCallback, type ChangeEvent } from 'react';
import MitmTraffic, { type TrafficJumpTarget } from './pages/MitmTraffic';
import Conversations, { type ConversationJumpTarget } from './pages/Conversations';
import { SSEProvider, useSSEContext } from './contexts/SSEContext';
import { PlaybackBar } from './components/PlaybackBar';
import {
  downloadServerRecording,
  fetchRecordStatus,
  formatPlaybackTime,
  parseRecordingJSONL,
  startServerRecording,
  stopServerRecording,
  type RecordStatus,
} from './utils/recording';

type Tab = 'mitm' | 'conversations';

const TAB_VALUES: Tab[] = ['mitm', 'conversations'];

function getTabFromHash(): Tab {
  const hash = window.location.hash.slice(1);
  return TAB_VALUES.includes(hash as Tab) ? (hash as Tab) : 'mitm';
}

function AppContent() {
  const [activeTab, setActiveTab] = useState<Tab>(getTabFromHash);
  const {
    isTrafficConnected,
    isLLMConnected,
    serverMode,
    offlineMode,
    offlineError,
    playback,
    startPlayback,
    togglePlayback,
    seekPlayback,
    setPlaybackSpeed,
    exitPlayback,
  } = useSSEContext();

  const [recordStatus, setRecordStatus] = useState<RecordStatus>({
    recording: false,
    event_count: 0,
    duration_ms: 0,
    masked: true,
    has_file: false,
  });
  const [recordBusy, setRecordBusy] = useState(false);
  const [actionError, setActionError] = useState<string | null>(null);
  const fileInputRef = useRef<HTMLInputElement>(null);
  const jumpNonceRef = useRef(0);
  const [trafficJumpTarget, setTrafficJumpTarget] = useState<TrafficJumpTarget | null>(null);
  const [conversationJumpTarget, setConversationJumpTarget] = useState<ConversationJumpTarget | null>(null);

  // 从 URL hash 同步状态
  useEffect(() => {
    const handleHashChange = () => {
      setActiveTab(getTabFromHash());
    };
    window.addEventListener('hashchange', handleHashChange);
    return () => window.removeEventListener('hashchange', handleHashChange);
  }, []);

  // Fetch initial recording status once in live mode only
  useEffect(() => {
    if (serverMode !== 'live') return;
    fetchRecordStatus()
      .then(setRecordStatus)
      .catch(() => {
        // Ignore if running in static/non-recording environment
      });
  }, [serverMode]);

  // Poll recording progress only while actively recording
  useEffect(() => {
    if (!recordStatus.recording) return;
    const timer = setInterval(() => {
      fetchRecordStatus().then(setRecordStatus).catch(() => {});
    }, 1000);
    return () => clearInterval(timer);
  }, [recordStatus.recording]);

  const handleToggleRecording = useCallback(async () => {
    if (recordBusy) return;
    setRecordBusy(true);
    setActionError(null);
    try {
      if (recordStatus.recording) {
        const stopped = await stopServerRecording();
        setRecordStatus(stopped);
        if (stopped.has_file) {
          await downloadServerRecording();
        }
      } else {
        const started = await startServerRecording(true);
        setRecordStatus(started);
      }
    } catch (err) {
      setActionError(err instanceof Error ? err.message : 'Recording action failed');
    } finally {
      setRecordBusy(false);
    }
  }, [recordBusy, recordStatus.recording]);

  const handleOpenRecordingClick = useCallback(() => {
    fileInputRef.current?.click();
  }, []);

  const handleFileChange = useCallback(
    async (e: ChangeEvent<HTMLInputElement>) => {
      const file = e.target.files?.[0];
      e.target.value = '';
      if (!file) return;

      setActionError(null);
      try {
        const text = await file.text();
        const parsed = parseRecordingJSONL(text, { allowEmpty: offlineMode });
        startPlayback(parsed, file.name, { instant: offlineMode });
      } catch (err) {
        setActionError(err instanceof Error ? err.message : 'Invalid recording file');
      }
    },
    [startPlayback, offlineMode],
  );

  const switchTab = useCallback((tab: Tab) => {
    setActiveTab(tab);
    window.location.hash = tab;
  }, []);

  const handleJumpToTraffic = useCallback(
    (requestId: string) => {
      jumpNonceRef.current += 1;
      setTrafficJumpTarget({ requestId, nonce: jumpNonceRef.current });
      switchTab('mitm');
    },
    [switchTab],
  );

  const handleJumpToConversation = useCallback(
    (conversationId: string, messageId?: string) => {
      jumpNonceRef.current += 1;
      setConversationJumpTarget({ conversationId, messageId, nonce: jumpNonceRef.current });
      switchTab('conversations');
    },
    [switchTab],
  );

  const isCurrentConnected = activeTab === 'mitm' ? isTrafficConnected : isLLMConnected;

  return (
    <div className="h-screen bg-bg-50 flex flex-col overflow-hidden">
      {/* Header */}
      <header className="bg-white border-b border-bg-200 flex-shrink-0 z-10">
        <div className="w-full px-6 py-4">
          <div className="flex items-center justify-between">
            <div className="flex items-center gap-3">
              <div className="w-8 h-8 rounded-lg bg-bg-800 flex items-center justify-center">
                <svg className="w-4 h-4 text-white" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                  <path strokeLinecap="round" strokeLinejoin="round" strokeWidth={2} d="M13 10V3L4 14h7v7l9-11h-7z" />
                </svg>
              </div>
              <div>
                <h1 className="text-lg font-semibold text-bg-900">Linko</h1>
                <p className="text-xs text-bg-500">Proxy & Monitor</p>
              </div>
            </div>

            {/* Tab Navigation - Moved to header for sticky positioning */}
            <div className="flex items-center gap-4">
              <ul className="flex items-center gap-1 p-1 bg-bg-100 rounded-lg">
                <li>
                  <button
                    onClick={() => switchTab('mitm')}
                    className={`px-4 py-1.5 text-sm font-medium rounded-md transition-colors ${
                      activeTab === 'mitm'
                        ? 'bg-white text-accent-600 shadow-sm'
                        : 'text-bg-600 hover:text-bg-800'
                    }`}
                  >
                    MITM
                  </button>
                </li>
                <li>
                  <button
                    onClick={() => switchTab('conversations')}
                    className={`px-4 py-1.5 text-sm font-medium rounded-md transition-colors ${
                      activeTab === 'conversations'
                        ? 'bg-white text-accent-600 shadow-sm'
                        : 'text-bg-600 hover:text-bg-800'
                    }`}
                  >
                    LLM
                  </button>
                </li>
              </ul>
              <span className="w-px h-6 bg-bg-200" />
              <div className="flex items-center gap-2">
                {!offlineMode && !playback.active && (
                  <button
                    type="button"
                    disabled={recordBusy}
                    onClick={handleToggleRecording}
                    className={`flex items-center gap-1.5 px-3 py-1.5 text-xs font-medium rounded-lg border transition-colors ${
                      recordStatus.recording
                        ? 'bg-red-50 border-red-300 text-red-700 hover:bg-red-100'
                        : 'bg-white border-bg-300 text-bg-700 hover:bg-bg-100'
                    }`}
                    title={recordStatus.recording ? 'Stop recording and download file' : 'Start recording traffic and LLM events'}
                  >
                    <span
                      className={`w-2 h-2 rounded-full ${
                        recordStatus.recording ? 'bg-red-500 animate-pulse' : 'bg-red-400'
                      }`}
                    />
                    {recordStatus.recording
                      ? `Stop (${recordStatus.event_count} · ${formatPlaybackTime(recordStatus.duration_ms)})`
                      : 'Record'}
                  </button>
                )}

                <button
                  type="button"
                  onClick={handleOpenRecordingClick}
                  disabled={recordStatus.recording}
                  className="px-3 py-1.5 text-xs font-medium rounded-lg border border-bg-300 bg-white text-bg-700 hover:bg-bg-100 disabled:opacity-50 transition-colors"
                  title="Load a .linko.jsonl recording file for timeline playback"
                >
                  Open Recording
                </button>
                <input
                  ref={fileInputRef}
                  type="file"
                  accept=".jsonl,.json"
                  onChange={handleFileChange}
                  className="hidden"
                />
              </div>
              <span className="w-px h-6 bg-bg-200" />
              <div className="flex items-center gap-2 text-sm text-bg-600">
                <div
                  className={`w-2 h-2 rounded-full ${
                    offlineMode
                      ? 'bg-sky-500'
                      : playback.active
                        ? 'bg-amber-500'
                        : isCurrentConnected
                          ? 'bg-emerald-500'
                          : 'bg-amber-400 animate-pulse'
                  }`}
                />
                <span>
                  {offlineMode
                    ? 'Offline'
                    : playback.active
                      ? 'Playback'
                      : isCurrentConnected
                        ? 'Connected'
                        : 'Connecting...'}
                </span>
              </div>
            </div>
          </div>
        </div>
      </header>

      <PlaybackBar
        playback={playback}
        offlineMode={offlineMode}
        onTogglePlay={togglePlayback}
        onSeek={seekPlayback}
        onSpeedChange={setPlaybackSpeed}
        onExit={exitPlayback}
      />

      {(actionError || offlineError) && (
        <div className="bg-red-50 border-b border-red-200 px-6 py-2 flex items-center justify-between text-xs text-red-700 flex-shrink-0">
          <span>{actionError || offlineError}</span>
          {actionError && (
            <button
              type="button"
              onClick={() => setActionError(null)}
              className="text-red-500 hover:text-red-700 font-medium"
            >
              Dismiss
            </button>
          )}
        </div>
      )}

      {/* Main Content */}
      <main className="flex-1 min-h-0 flex flex-col overflow-hidden px-6 py-6">
        {/* Tab Content - Both panes share the same absolute layout and only toggle
            visibility, so the hidden pane keeps its height and scroll position. */}
        <div className="relative flex-1 min-h-0">
          <div
            aria-hidden={activeTab !== 'mitm'}
            className={`absolute inset-0 flex flex-col ${
              activeTab === 'mitm' ? '' : 'invisible pointer-events-none'
            }`}
          >
            <MitmTraffic
              jumpTarget={trafficJumpTarget}
              onJumpToConversation={handleJumpToConversation}
            />
          </div>
          <div
            aria-hidden={activeTab !== 'conversations'}
            className={`absolute inset-0 flex flex-col ${
              activeTab === 'conversations' ? '' : 'invisible pointer-events-none'
            }`}
          >
            <Conversations
              jumpTarget={conversationJumpTarget}
              onJumpToTraffic={handleJumpToTraffic}
            />
          </div>
        </div>
      </main>

      {/* Footer */}
      <footer className="border-t border-bg-200 flex-shrink-0">
        <div className="w-full px-6 py-4">
          <div className="flex items-center justify-between text-xs text-bg-400">
            <span>Linko Monitor</span>
          </div>
        </div>
      </footer>
    </div>
  );
}

function App() {
  return (
    <SSEProvider>
      <AppContent />
    </SSEProvider>
  );
}

export default App;
