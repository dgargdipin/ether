import { lazy, type ComponentType, type LazyExoticComponent } from "react";

type Loader<T> = () => Promise<{ default: T }>;

// Every loader handed to lazyComponent, in the order the modules declaring
// them were evaluated.
const loaders = new Set<() => Promise<unknown>>();

// The same bound React.lazy puts on its component type.
type AnyComponent = ComponentType<any>;

/**
 * React.lazy, plus a record of the loader so tests can load every split
 * module before they start. Use this instead of importing `lazy` from React.
 */
export function lazyComponent<T extends AnyComponent>(load: Loader<T>): LazyExoticComponent<T> {
  loaders.add(load);
  return lazy(load);
}

/**
 * Load every module behind a lazyComponent, including ones declared by
 * modules that this load brings in, until nothing new turns up. A lazy
 * component whose module is already loaded renders after one microtask, so
 * after this no render waits on a module fetch or transform.
 */
export async function preloadLazyComponents() {
  const done = new Set<() => Promise<unknown>>();
  for (;;) {
    const next = [...loaders].filter((load) => !done.has(load));
    if (next.length === 0) return;
    for (const load of next) done.add(load);
    await Promise.all(next.map((load) => load()));
  }
}
