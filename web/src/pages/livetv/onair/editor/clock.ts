import { useEffect, useRef, useState } from "react";
export function useStageClock(
  duration: number,
  opts: { loop?: boolean; rate?: number; playing?: boolean } = {},
) {
  const [position, setPosition] = useState({ time: 0, revision: 0 }),
    [playing, setPlaying] = useState(opts.playing ?? false),
    [loop, setLoop] = useState(opts.loop ?? true),
    [rate, setRate] = useState(opts.rate ?? 1);
  const current = useRef(position);
  useEffect(() => {
    if (current.current.time <= duration) return;
    current.current = { time: duration, revision: current.current.revision + 1 };
    setPosition(current.current);
  }, [duration]);
  useEffect(() => {
    if (!playing) return;
    let frame = 0,
      last = performance.now();
    const tick = (now: number) => {
      let time = current.current.time + ((now - last) / 1000) * rate;
      let revision = current.current.revision;
      last = now;
      if (time >= duration) {
        if (loop) {
          time %= duration;
          revision++;
        } else {
          time = duration;
          setPlaying(false);
        }
      }
      current.current = { time, revision };
      setPosition(current.current);
      if (time < duration || loop) frame = requestAnimationFrame(tick);
    };
    frame = requestAnimationFrame(tick);
    return () => cancelAnimationFrame(frame);
  }, [duration, playing, loop, rate]);
  return {
    time: Math.min(position.time, duration),
    revision: position.revision,
    playing,
    setPlaying,
    seek: (t: number) => {
      current.current = {
        time: Math.max(0, Math.min(duration, t)),
        revision: current.current.revision + 1,
      };
      setPosition(current.current);
    },
    loop,
    setLoop,
    rate,
    setRate,
  };
}
