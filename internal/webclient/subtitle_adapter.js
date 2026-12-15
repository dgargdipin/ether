// Ether's progressive External subtitle adapter for the pinned Jellyfin Web.
// Only tracks explicitly marked by the broker enter this path.
(() => {
    const players = new WeakMap();
    const tracks = new WeakMap();
    function stop(player, slot) {
        const slots = players.get(player);
        if (!slots) return;
        for (const [key, state] of slots) {
            if (slot !== undefined && key !== slot) continue;
            state.close();
            slots.delete(key);
        }
    }
    function start(player, video, stream, item, slot, url) {
        stop(player, slot);
        let slots = players.get(player);
        if (!slots) players.set(player, (slots = new Map()));
        let reusable = tracks.get(video);
        if (!reusable) tracks.set(video, (reusable = new Map()));
        let entry = reusable.get(slot);
        if (!entry) reusable.set(slot, (entry = { tracks: new Map() }));
        if (entry.owner) stop(entry.owner.player, slot);
        const language = stream.Language || 'und';
        let track = entry.tracks.get(language);
        if (!track) {
            track = video.addTextTrack('subtitles', '', language);
            entry.tracks.set(language, track);
        }
        track.mode = 'showing';
        let controller,
            timer,
            generation = 0,
            requestedAt = 0,
            cueOffset;
        const cues = new Map();
        const offset = () =>
            ((player._currentPlayOptions && player._currentPlayOptions.transcodingOffsetTicks) || 0) / 1e7;
        const clear = () => {
            for (const cue of cues.values()) track.removeCue(cue);
            cues.clear();
        };
        const cancel = () => {
            generation++;
            if (controller) controller.abort();
            controller = undefined;
            clearTimeout(timer);
        };
        const prune = () => {
            for (const [key, cue] of cues) {
                if (cue.endTime >= video.currentTime - 30) continue;
                track.removeCue(cue);
                cues.delete(key);
            }
        };
        const merge = (data, requestOffset) => {
            if (data.Error) throw new Error(data.Error);
            for (const event of data.TrackEvents || []) {
                const begin = Math.max(0, event.StartPositionTicks / 1e7 - requestOffset);
                const end = event.EndPositionTicks / 1e7 - requestOffset;
                if (!(end > begin) || end < video.currentTime - 30) continue;
                const key = JSON.stringify([begin, end, event.Text]);
                if (cues.has(key)) continue;
                // JSON text comes from the server's plain ASS parser. Native
                // WebVTT interprets markup, so escape release-supplied text.
                const text = event.Text.replace(/\\N/g, '\n')
                    .replace(/&/g, '&amp;')
                    .replace(/</g, '&lt;')
                    .replace(/>/g, '&gt;');
                const cue = new VTTCue(begin, end, text);
                track.addCue(cue);
                cues.set(key, cue);
            }
        };
        async function load(snapshot = false) {
            cancel();
            if (entry.owner !== state || video.ended || (video.paused && !snapshot)) return;
            const current = generation;
            const isCurrent = () => entry.owner === state && current === generation;
            const request = new AbortController();
            controller = request;
            const target = new URL(url, document.baseURI);
            requestedAt = video.currentTime;
            const requestOffset = offset();
            if (cueOffset !== requestOffset) clear();
            cueOffset = requestOffset;
            prune();
            target.searchParams.set(
                'from_ms',
                Math.floor(Math.max(0, requestedAt + requestOffset - 2) * 1000)
            );
            // The broker sends a batch for the requested window or a blank
            // keepalive after four seconds. Bound a paused read even if it stalls.
            if (snapshot) timer = setTimeout(() => request.abort(), 6000);
            let reconnect = false;
            try {
                const response = await fetch(target, {
                    signal: request.signal
                });
                if (!isCurrent() || request.signal.aborted) return;
                if (!response.ok) throw new Error('subtitle request failed');
                if (!(response.headers.get('Content-Type') || '').includes('application/x-ndjson')) {
                    const data = await response.json();
                    if (isCurrent() && !request.signal.aborted) merge(data, requestOffset);
                    return;
                }
                const reader = response.body.getReader();
                const decoder = new TextDecoder();
                let pending = '';
                for (;;) {
                    const { value, done } = await reader.read();
                    if (!isCurrent() || request.signal.aborted) return;
                    pending += done ? decoder.decode() : decoder.decode(value, { stream: true });
                    prune();
                    let start = 0;
                    let end;
                    while ((end = pending.indexOf('\n', start)) >= 0) {
                        if (end - start > 1048576) throw new Error('subtitle line too large');
                        const line = pending.slice(start, end);
                        start = end + 1;
                        if (line.trim()) merge(JSON.parse(line), requestOffset);
                        if (snapshot) return;
                    }
                    pending = pending.slice(start);
                    if (pending.length > 1048576) throw new Error('subtitle line too large');
                    if (done) {
                        if (pending.trim()) merge(JSON.parse(pending), requestOffset);
                        reconnect = true;
                        break;
                    }
                }
            } catch (error) {
                reconnect = error.name !== 'AbortError';
            } finally {
                request.abort();
                if (isCurrent()) {
                    controller = undefined;
                    clearTimeout(timer);
                    if (reconnect && !snapshot && !video.paused && !video.ended) {
                        timer = setTimeout(() => load(), 2000);
                    }
                }
            }
        }
        const onPause = () => cancel();
        const onPlay = () => load();
        const onSeek = () => {
            const position = video.currentTime;
            const covered =
                cueOffset === offset() &&
                Array.from(cues.values()).some((cue) => cue.startTime <= position && position < cue.endTime);
            if (!covered) clear();
            if (video.paused && covered) cancel();
            else load(video.paused);
        };
        const onEnd = () => stop(player, slot);
        const onTime = () => {
            if (!video.paused && Math.abs(video.currentTime - requestedAt) > 60) load();
        };
        const state = {
            player,
            close() {
                cancel();
                if (entry.owner === state) {
                    clear();
                    track.mode = 'disabled';
                    entry.owner = undefined;
                }
                video.removeEventListener('pause', onPause);
                video.removeEventListener('play', onPlay);
                video.removeEventListener('seeking', onSeek);
                video.removeEventListener('ended', onEnd);
                video.removeEventListener('emptied', onEnd);
                video.removeEventListener('timeupdate', onTime);
            }
        };
        entry.owner = state;
        slots.set(slot, state);
        video.addEventListener('pause', onPause);
        video.addEventListener('play', onPlay);
        video.addEventListener('seeking', onSeek);
        video.addEventListener('ended', onEnd);
        video.addEventListener('emptied', onEnd);
        video.addEventListener('timeupdate', onTime);
        player.setCueAppearance();
        load();
    }
    window.__etherSubtitles = { start, stop };
})();
