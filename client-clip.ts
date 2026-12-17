// Export only the selected audio as a compact mono PCM WAV. The server still
// validates the result, applies volume, and encodes the library MP3.
export const prepareClientClip = async (source: File, start: number, end: number): Promise<File> => {
    if (!Number.isFinite(start) || !Number.isFinite(end) || start < 0 || end <= start || end - start > 5.000001) {
        throw new Error('Choose a valid clip up to five seconds.');
    }
    if (!window.OfflineAudioContext) throw new Error('This browser cannot prepare audio clips. Try Chrome or Firefox.');
    const decoder = new window.OfflineAudioContext(1, 1, 22050);
    let decoded: AudioBuffer;
    try { decoded = await decoder.decodeAudioData(await source.arrayBuffer()); }
    catch { throw new Error('Could not prepare this audio. Try another MP3, Ogg, or WAV file.'); }
    if (end > decoded.duration + 0.025) throw new Error('The selected clip ends after the audio. Choose the clip again.');
    const first = Math.floor(start * decoded.sampleRate);
    const last = Math.min(decoded.length, Math.floor(end * decoded.sampleRate));
    const length = last - first;
    if (length <= 0) throw new Error('Choose a non-empty audio clip.');
    const data = new ArrayBuffer(44 + length * 2);
    const view = new DataView(data);
    const text = (offset: number, value: string) => {for (let i = 0; i < value.length; i++) view.setUint8(offset + i, value.charCodeAt(i));};
    text(0, 'RIFF'); view.setUint32(4, 36 + length * 2, true); text(8, 'WAVE'); text(12, 'fmt ');
    view.setUint32(16, 16, true); view.setUint16(20, 1, true); view.setUint16(22, 1, true);
    view.setUint32(24, decoded.sampleRate, true); view.setUint32(28, decoded.sampleRate * 2, true);
    view.setUint16(32, 2, true); view.setUint16(34, 16, true); text(36, 'data'); view.setUint32(40, length * 2, true);
    const channels = Array.from({length: decoded.numberOfChannels}, (_, index) => decoded.getChannelData(index));
    for (let index = 0; index < length; index++) {
        let sample = 0;
        for (const channel of channels) sample += channel[first + index]! / channels.length;
        sample = Math.max(-1, Math.min(1, sample));
        view.setInt16(44 + index * 2, Math.round(sample * (sample < 0 ? 32768 : 32767)), true);
    }
    return new File([data], 'selected-clip.wav', {type: 'audio/wav'});
};
