import { useState, useEffect, useCallback, useMemo } from 'react';
import { useSSEContext, TrafficEvent } from '../contexts/SSEContext';

export interface UseTrafficReturn {
  events: TrafficEvent[];
  isConnected: boolean;
  isPlayback: boolean;
  error: string | null;
  search: string;
  setSearch: (search: string) => void;
  clear: () => void;
  reconnect: () => void;
}

export function useTraffic(): UseTrafficReturn {
  const {
    trafficAllEvents$,
    isTrafficConnected,
    trafficError,
    playback,
    clearTraffic,
    reconnectTraffic,
  } = useSSEContext();
  const [storedEvents, setStoredEvents] = useState<TrafficEvent[]>([]);
  const [search, setSearch] = useState('');

  useEffect(() => {
    return trafficAllEvents$.subscribe((allEvents: TrafficEvent[]) => {
      setStoredEvents(allEvents);
    });
  }, [trafficAllEvents$]);

  const events = useMemo(() => {
    if (!search) return storedEvents;
    const term = search.toLowerCase();
    return storedEvents.filter((event) => {
      const searchable = [
        event.hostname,
        event.request?.url,
        event.request?.method,
        event.response?.status_code != null ? String(event.response.status_code) : '',
        event.response?.status,
      ]
        .filter(Boolean)
        .join(' ')
        .toLowerCase();
      return searchable.includes(term);
    });
  }, [storedEvents, search]);

  const clear = useCallback(() => {
    setStoredEvents([]);
    clearTraffic();
  }, [clearTraffic]);

  return {
    events,
    isConnected: isTrafficConnected,
    isPlayback: playback.active,
    error: trafficError,
    search,
    setSearch,
    clear,
    reconnect: reconnectTraffic,
  };
}
