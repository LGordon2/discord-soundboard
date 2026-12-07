// A short, locally synthesized FF7 victory motif; no recording or network fetch.
export const createUploadVictory = (stopOtherAudio: () => void) => {
    let context: AudioContext | null = null;
    let ready: Promise<void> | null = null;
    let version = 0;
    const voices = new Set<OscillatorNode>();
    const enabled = () => document.documentElement.classList.contains('theme-materia') &&
        !(document.getElementById('mute-sounds-checkbox') as HTMLInputElement | null)?.checked && !document.hidden;
    const stop = () => {
        version++;
        for (const voice of voices) {
            try { voice.stop(); } catch { /* Already ended. */ }
            voice.disconnect();
        }
        voices.clear();
    };
    const prepare = () => {
        stop();
        ready = null;
        if (!enabled()) return;
        try {
            // Unlock during Submit's user gesture, before awaiting the upload.
            context ??= new window.AudioContext();
            ready = context.resume().catch(() => {});
        } catch { /* Audio is optional, including in browsers without Web Audio. */ }
    };
    const play = () => {
        stop();
        const request = version;
        if (!enabled() || !context || !ready) return;
        void ready.then(() => {
            if (request !== version || !enabled() || context?.state !== 'running') return;
            try {
                stopOtherAudio();
                let start = context.currentTime + 0.025;
                // Three pickups, then the familiar rising victory phrase.
                const melody = [[74, 0.125], [74, 0.125], [74, 0.125], [74, 0.375],
                    [70, 0.375], [72, 0.375], [74, 0.125], [72, 0.125], [74, 0.9]] as const;
                for (const [note, duration] of melody) {
                    for (const [octave, volume, type] of [[0, 0.06, 'square'], [-12, 0.09, 'triangle']] as const) {
                        const voice = context.createOscillator();
                        const envelope = context.createGain();
                        voice.type = type;
                        voice.frequency.value = 440 * 2 ** ((note + octave - 69) / 12);
                        envelope.gain.setValueAtTime(0, start);
                        envelope.gain.linearRampToValueAtTime(volume, start + 0.008);
                        envelope.gain.setValueAtTime(volume, start + duration * 0.7);
                        envelope.gain.linearRampToValueAtTime(0, start + duration);
                        voice.connect(envelope); envelope.connect(context.destination);
                        voices.add(voice);
                        voice.onended = () => {voices.delete(voice);voice.disconnect();envelope.disconnect();};
                        voice.start(start); voice.stop(start + duration);
                    }
                    start += duration;
                }
            } catch { stop(); /* Never turn a saved upload into an error. */ }
        });
    };
    document.addEventListener('change', event => {
        if ((event.target as HTMLElement | null)?.id === 'soundboard-theme' || !enabled()) stop();
    });
    document.addEventListener('click', event => {
        if (event.target instanceof Element && event.target.closest('[data-action="preview"], [data-library-preview], #preview-upload-clip')) stop();
    });
    document.addEventListener('visibilitychange', () => {if (document.hidden) stop();});
    window.addEventListener('pagehide', () => {
        stop();
        void context?.close().catch(() => {});
        context = null; ready = null;
    });
    return {prepare, play};
};
