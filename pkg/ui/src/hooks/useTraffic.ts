import { useState, useEffect, useCallback, useMemo } from 'react';
import { useSSEContext, TrafficEvent } from '../contexts/SSEContext';

export type StatusClass = '2xx' | '3xx' | '4xx' | '5xx' | 'none';

export function getStatusClass(event: TrafficEvent): StatusClass {
  const code = event.response?.status_code;
  if (code == null) return 'none';
  switch (Math.floor(code / 100)) {
    case 2:
      return '2xx';
    case 3:
      return '3xx';
    case 4:
      return '4xx';
    case 5:
      return '5xx';
    default:
      return 'none';
  }
}

export interface UseTrafficReturn {
  events: TrafficEvent[];
  allEvents: TrafficEvent[];
  totalCount: number;
  isConnected: boolean;
  isPlayback: boolean;
  error: string | null;
  search: string;
  setSearch: (search: string) => void;
  statusClasses: StatusClass[];
  toggleStatusClass: (statusClass: StatusClass) => void;
  method: string;
  setMethod: (method: string) => void;
  hostname: string;
  setHostname: (hostname: string) => void;
  availableMethods: string[];
  availableHostnames: string[];
  hasActiveFilters: boolean;
  clearFilters: () => void;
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
  const [statusClasses, setStatusClasses] = useState<StatusClass[]>([]);
  const [method, setMethod] = useState('');
  const [hostname, setHostname] = useState('');

  useEffect(() => {
    return trafficAllEvents$.subscribe((allEvents: TrafficEvent[]) => {
      setStoredEvents(allEvents);
    });
  }, [trafficAllEvents$]);

  const availableMethods = useMemo(() => {
    const set = new Set<string>();
    for (const event of storedEvents) {
      if (event.request?.method) set.add(event.request.method);
    }
    return Array.from(set).sort();
  }, [storedEvents]);

  const availableHostnames = useMemo(() => {
    const set = new Set<string>();
    for (const event of storedEvents) {
      if (event.hostname) set.add(event.hostname);
    }
    return Array.from(set).sort();
  }, [storedEvents]);

  const events = useMemo(() => {
    const term = search.trim().toLowerCase();
    return storedEvents.filter((event) => {
      if (hostname && event.hostname !== hostname) return false;
      if (method && event.request?.method !== method) return false;
      if (statusClasses.length > 0 && !statusClasses.includes(getStatusClass(event))) return false;
      if (!term) return true;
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
  }, [storedEvents, search, statusClasses, method, hostname]);

  const toggleStatusClass = useCallback((statusClass: StatusClass) => {
    setStatusClasses((prev) =>
      prev.includes(statusClass)
        ? prev.filter((item) => item !== statusClass)
        : [...prev, statusClass]
    );
  }, []);

  const clearFilters = useCallback(() => {
    setSearch('');
    setStatusClasses([]);
    setMethod('');
    setHostname('');
  }, []);

  const hasActiveFilters = search !== '' || statusClasses.length > 0 || method !== '' || hostname !== '';

  const clear = useCallback(() => {
    setStoredEvents([]);
    clearTraffic();
  }, [clearTraffic]);

  return {
    events,
    allEvents: storedEvents,
    totalCount: storedEvents.length,
    isConnected: isTrafficConnected,
    isPlayback: playback.active,
    error: trafficError,
    search,
    setSearch,
    statusClasses,
    toggleStatusClass,
    method,
    setMethod,
    hostname,
    setHostname,
    availableMethods,
    availableHostnames,
    hasActiveFilters,
    clearFilters,
    clear,
    reconnect: reconnectTraffic,
  };
}
