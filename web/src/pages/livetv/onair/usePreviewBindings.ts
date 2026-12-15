import { useAsync } from "../../../lib/hooks";
import { onair, type Bindings } from "./model";

const empty: Bindings = {};

export function usePreviewBindings(channel: string, at: string, viewer: string, moment?: string) {
  const valid = !!channel && Number.isFinite(Date.parse(at));
  const state = useAsync(
    (signal) =>
      valid
        ? onair.bindings({ channel, at: new Date(at).toISOString(), viewer, moment }, signal)
        : Promise.resolve(empty),
    [channel, at, viewer, moment],
  );
  return {
    reload: state.reload,
    error: valid ? state.error : null,
    bindings: valid && !state.loading && !state.error ? (state.data ?? empty) : empty,
  };
}
