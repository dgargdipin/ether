import { useCallback, useEffect, useRef, useState } from "react";

export type StudioHistoryOptions = {
  /** Maximum number of undo snapshots retained. Defaults to 100. */
  max?: number;
  /** Enable Cmd/Ctrl+Z and Cmd/Ctrl+Shift+Z / Ctrl+Y shortcuts. Defaults to true. */
  enabled?: boolean;
};

export type StudioHistoryResult<T> = {
  commit(next: T): void;
  beginGesture(): void;
  endGesture(): void;
  undo(): void;
  undoIfCurrent(expected: T): void;
  redo(): void;
  canUndo: boolean;
  canRedo: boolean;
  clear(): void;
};

/**
 * Undo/redo history hook with pointer-gesture batching and global keyboard shortcuts.
 * Multiple `commit` calls between `beginGesture()` and `endGesture()` collapse into
 * a single undo snapshot captured when the gesture starts.
 */
export function useStudioHistory<T>(
  value: T,
  onChange: (next: T) => void,
  opts?: StudioHistoryOptions,
): StudioHistoryResult<T> {
  const max = opts?.max ?? 100;
  const enabled = opts?.enabled !== false;

  const currentRef = useRef<T>(value);
  currentRef.current = value;

  const onChangeRef = useRef(onChange);
  onChangeRef.current = onChange;

  const maxRef = useRef(max);
  maxRef.current = max;

  const pastRef = useRef<T[]>([]);
  const futureRef = useRef<T[]>([]);
  const gestureActiveRef = useRef(false);
  const gestureCommittedRef = useRef(false);
  const gestureStartRef = useRef<T>(value);

  const [flags, setFlags] = useState({ canUndo: false, canRedo: false });

  const syncFlags = useCallback(() => {
    const canUndo = pastRef.current.length > 0;
    const canRedo = futureRef.current.length > 0;
    setFlags((prev) =>
      prev.canUndo === canUndo && prev.canRedo === canRedo ? prev : { canUndo, canRedo },
    );
  }, []);

  const pushPast = useCallback((snapshot: T) => {
    pastRef.current.push(snapshot);
    const limit = Math.max(1, maxRef.current);
    if (pastRef.current.length > limit) {
      pastRef.current.splice(0, pastRef.current.length - limit);
    }
  }, []);

  const beginGesture = useCallback(() => {
    if (!gestureActiveRef.current) {
      gestureActiveRef.current = true;
      gestureCommittedRef.current = false;
      gestureStartRef.current = currentRef.current;
    }
  }, []);

  const endGesture = useCallback(() => {
    gestureActiveRef.current = false;
    gestureCommittedRef.current = false;
  }, []);

  const commit = useCallback(
    (next: T) => {
      if (gestureActiveRef.current) {
        if (!gestureCommittedRef.current) {
          pushPast(gestureStartRef.current);
          futureRef.current = [];
          gestureCommittedRef.current = true;
        }
      } else {
        pushPast(currentRef.current);
        futureRef.current = [];
      }
      currentRef.current = next;
      syncFlags();
      onChangeRef.current(next);
    },
    [pushPast, syncFlags],
  );

  const undo = useCallback(() => {
    gestureActiveRef.current = false;
    gestureCommittedRef.current = false;
    if (pastRef.current.length === 0) return;
    const prev = pastRef.current.pop() as T;
    futureRef.current.push(currentRef.current);
    currentRef.current = prev;
    syncFlags();
    onChangeRef.current(prev);
  }, [syncFlags]);

  const redo = useCallback(() => {
    gestureActiveRef.current = false;
    gestureCommittedRef.current = false;
    if (futureRef.current.length === 0) return;
    const next = futureRef.current.pop() as T;
    pushPast(currentRef.current);
    currentRef.current = next;
    syncFlags();
    onChangeRef.current(next);
  }, [pushPast, syncFlags]);

  const clear = useCallback(() => {
    pastRef.current = [];
    futureRef.current = [];
    gestureActiveRef.current = false;
    gestureCommittedRef.current = false;
    syncFlags();
  }, [syncFlags]);

  useEffect(() => {
    if (!enabled) return;
    const onKeyDown = (e: KeyboardEvent) => {
      const targetEl =
        e.target instanceof Element
          ? e.target
          : e.target instanceof Node
            ? e.target.parentElement
            : null;
      if (targetEl?.closest('input, textarea, select, [contenteditable="true"]')) return;
      if (e.altKey) return;

      const key = e.key.toLowerCase();
      if ((e.metaKey || e.ctrlKey) && key === "z") {
        e.preventDefault();
        if (e.shiftKey) redo();
        else undo();
      } else if (e.ctrlKey && !e.metaKey && !e.shiftKey && key === "y") {
        e.preventDefault();
        redo();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [enabled, undo, redo]);

  return {
    commit,
    beginGesture,
    endGesture,
    undo,
    undoIfCurrent(expected) {
      if (currentRef.current === expected) undo();
    },
    redo,
    canUndo: flags.canUndo,
    canRedo: flags.canRedo,
    clear,
  };
}
