import { useState, useEffect, useCallback } from 'react';
import { useSSEContext, Conversation as ConversationType } from '../contexts/SSEContext';

export interface UseLLMConversationReturn {
  conversations: ConversationType[];
  currentConversationId: string | null;
  setCurrentConversationId: (id: string | null) => void;
  isConnected: boolean;
  isPlayback: boolean;
  error: string | null;
  clear: () => void;
  reconnect: () => void;
}

export function useLLMConversation(): UseLLMConversationReturn {
  const {
    llmConversations$,
    isLLMConnected,
    llmError,
    playback,
    clearLLM,
    reconnectLLM,
  } = useSSEContext();
  const [conversations, setConversations] = useState<ConversationType[]>([]);
  const [currentConversationId, setCurrentConversationId] = useState<string | null>(null);

  useEffect(() => {
    return llmConversations$.subscribe((allConversations: ConversationType[]) => {
      setConversations([...allConversations]);
    });
  }, [llmConversations$]);

  const clear = useCallback(() => {
    setConversations([]);
    setCurrentConversationId(null);
    clearLLM();
  }, [clearLLM]);

  return {
    conversations,
    currentConversationId,
    setCurrentConversationId,
    isConnected: isLLMConnected,
    isPlayback: playback.active,
    error: llmError,
    clear,
    reconnect: reconnectLLM,
  };
}
