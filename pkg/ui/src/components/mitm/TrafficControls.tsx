import React, { useCallback } from 'react';
import type { StatusClass } from '../../hooks/useTraffic';

export interface TrafficControlsProps {
  search: string;
  onSearchChange: (value: string) => void;
  statusClasses: StatusClass[];
  onToggleStatusClass: (statusClass: StatusClass) => void;
  methods: string[];
  method: string;
  onMethodChange: (method: string) => void;
  hostnames: string[];
  hostname: string;
  onHostnameChange: (hostname: string) => void;
  hasActiveFilters: boolean;
  onClearFilters: () => void;
  shownCount: number;
  totalCount: number;
}

const STATUS_CLASSES: Array<{ value: StatusClass; label: string; activeClass: string }> = [
  { value: '2xx', label: '2xx', activeClass: 'bg-emerald-100 text-emerald-800 border-emerald-300' },
  { value: '3xx', label: '3xx', activeClass: 'bg-blue-100 text-blue-800 border-blue-300' },
  { value: '4xx', label: '4xx', activeClass: 'bg-amber-100 text-amber-800 border-amber-300' },
  { value: '5xx', label: '5xx', activeClass: 'bg-red-100 text-red-800 border-red-300' },
  { value: 'none', label: 'No response', activeClass: 'bg-gray-200 text-gray-800 border-gray-400' },
];

const SELECT_CLASSES =
  'px-3 py-1.5 border border-bg-300 rounded-lg text-sm bg-white text-bg-700 focus:ring-2 focus:ring-accent-500 focus:border-accent-500 outline-none transition-all duration-150';

export function TrafficControls({
  search,
  onSearchChange,
  statusClasses,
  onToggleStatusClass,
  methods,
  method,
  onMethodChange,
  hostnames,
  hostname,
  onHostnameChange,
  hasActiveFilters,
  onClearFilters,
  shownCount,
  totalCount,
}: TrafficControlsProps) {
  const handleSearchChange = useCallback((e: React.ChangeEvent<HTMLInputElement>) => {
    onSearchChange(e.target.value);
  }, [onSearchChange]);

  const handleMethodChange = useCallback((e: React.ChangeEvent<HTMLSelectElement>) => {
    onMethodChange(e.target.value);
  }, [onMethodChange]);

  const handleHostnameChange = useCallback((e: React.ChangeEvent<HTMLSelectElement>) => {
    onHostnameChange(e.target.value);
  }, [onHostnameChange]);

  // Keep the currently selected value selectable even if no event has it anymore
  const methodOptions = method && !methods.includes(method) ? [method, ...methods] : methods;
  const hostnameOptions =
    hostname && !hostnames.includes(hostname) ? [hostname, ...hostnames] : hostnames;

  return (
    <div className="bg-white rounded-xl border border-bg-200 p-4 mb-6 shadow-sm">
      <div className="flex flex-wrap items-center gap-3">
        <div className="flex items-center gap-2 flex-1 min-w-[200px]">
          <svg className="w-4 h-4 text-bg-400" fill="none" stroke="currentColor" viewBox="0 0 24 24">
            <path strokeLinecap="round" strokeLinejoin="round" strokeWidth={2} d="M21 21l-6-6m2-5a7 7 0 11-14 0 7 7 0 0114 0z" />
          </svg>
          <input
            type="text"
            value={search}
            onChange={handleSearchChange}
            placeholder="Search URLs, domains..."
            className="flex-1 px-3 py-1.5 border border-bg-300 rounded-lg text-sm focus:ring-2 focus:ring-accent-500 focus:border-accent-500 outline-none transition-all duration-150"
          />
          {search && (
            <button
              onClick={() => onSearchChange('')}
              className="text-bg-400 hover:text-bg-600 p-1"
              title="Clear search"
            >
              <svg className="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                <path strokeLinecap="round" strokeLinejoin="round" strokeWidth={2} d="M6 18L18 6M6 6l12 12" />
              </svg>
            </button>
          )}
        </div>
        <span className="text-xs text-bg-500 whitespace-nowrap">
          Showing <span className="font-semibold text-bg-800">{shownCount}</span> of {totalCount}
        </span>
        {hasActiveFilters && (
          <button
            onClick={onClearFilters}
            className="px-3 py-1.5 text-xs font-medium text-bg-700 bg-bg-100 rounded-lg hover:bg-bg-200 transition-colors duration-150"
          >
            Clear Filters
          </button>
        )}
      </div>
      <div className="flex flex-wrap items-center gap-2 mt-3">
        <span className="text-xs text-bg-500 mr-1">Status</span>
        {STATUS_CLASSES.map(({ value, label, activeClass }) => {
          const active = statusClasses.includes(value);
          return (
            <button
              key={value}
              type="button"
              onClick={() => onToggleStatusClass(value)}
              aria-pressed={active}
              className={`px-2.5 py-1 text-xs font-medium rounded-full border transition-colors duration-150 ${
                active
                  ? activeClass
                  : 'bg-white text-bg-600 border-bg-300 hover:bg-bg-50'
              }`}
            >
              {label}
            </button>
          );
        })}
        <span className="w-px h-4 bg-bg-200 mx-1" />
        <select
          aria-label="Filter by method"
          value={method}
          onChange={handleMethodChange}
          className={SELECT_CLASSES}
        >
          <option value="">All methods</option>
          {methodOptions.map((m) => (
            <option key={m} value={m}>{m}</option>
          ))}
        </select>
        <select
          aria-label="Filter by domain"
          value={hostname}
          onChange={handleHostnameChange}
          className={`${SELECT_CLASSES} max-w-[240px]`}
        >
          <option value="">All domains</option>
          {hostnameOptions.map((h) => (
            <option key={h} value={h}>{h}</option>
          ))}
        </select>
      </div>
    </div>
  );
}
