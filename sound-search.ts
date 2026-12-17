const normalize = (value: string) => value.normalize('NFKD').replace(/\p{M}/gu, '').toLocaleLowerCase();

// Reuse one distance row across all candidate words in a search. Each cell
// still contains the previous row's value until we overwrite it.
export const withinEditDistance = (left: string, right: string, limit: number, row: number[] = []): boolean => {
    if (Math.abs(left.length - right.length) > limit) return false;
    for (let j = 0; j <= right.length; j++) row[j] = j;
    for (let i = 1; i <= left.length; i++) {
        let diagonal = i - 1;
        row[0] = i;
        let minimum = i;
        for (let j = 1; j <= right.length; j++) {
            const above = row[j]!;
            const distance = Math.min(above + 1, row[j - 1]! + 1,
                diagonal + (left[i - 1] === right[j - 1] ? 0 : 1));
            row[j] = distance;
            diagonal = above;
            minimum = Math.min(minimum, distance);
        }
        if (minimum > limit) return false;
    }
    return row[right.length]! <= limit;
};

// Each indexed card keeps its normalized text and tokens until its description changes.
export const indexSound = (name: string, description = '') => {
    const text = normalize(`${name} ${description}`);
    return { description, text, words: text.match(/[\p{L}\p{N}]+/gu) || [] };
};

export const createSoundSearch = (query: string) => {
    const row: number[] = [];
    const normalizedQuery = normalize(query).trim();
    const queryWords = normalizedQuery.match(/[\p{L}\p{N}]+/gu) || [];
    return (sound: ReturnType<typeof indexSound> | string, description = '') => {
        if (!normalizedQuery) return true;
        const { text, words } = typeof sound === 'string' ? indexSound(sound, description) : sound;
        if (text.includes(normalizedQuery)) return true;
        // Emoji/punctuation searches remain literal instead of matching all rows.
        if (queryWords.length === 0) return false;
        return queryWords.every(term => {
            const budget = term.length >= 7 ? 2 : term.length >= 4 ? 1 : 0;
            return words.some(word => word.includes(term) ||
                (budget > 0 && withinEditDistance(term, word, budget, row)));
        });
    };
};
