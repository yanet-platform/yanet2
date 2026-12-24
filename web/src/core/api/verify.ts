interface Field {
    slot: number;
    required?: boolean;
    vector?: boolean;
    size?: number;
    align?: number;
    string?: boolean;
    table?: number;
    union?: Readonly<Record<number, number>>;
}

export type Table = readonly Field[];

/** Bind a generated accessor to the structural checks for its root. */
export const decoder = <T>(tables: readonly Table[], root: number, read: (bytes: Uint8Array) => T) =>
    (bytes: Uint8Array): T => {
        if (!new Verifier(bytes, tables).table(root, 0, 0)) {
            throw new Error('Invalid FlatBuffers message');
        }
        // Typed vector views are aligned relative to the underlying buffer.
        return read(bytes.byteOffset % 8 === 0 ? bytes : bytes.slice());
    };

class Verifier {
    private readonly data: DataView;
    private remaining: number;

    constructor(bytes: Uint8Array, private readonly tables: readonly Table[]) {
        this.data = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
        // Bound repeated visits to shared tables and vectors by the message size.
        this.remaining = bytes.byteLength;
    }

    private contains(start: number, size: number): boolean {
        return start >= 0 && start + size <= this.data.byteLength;
    }

    private follow(position: number): number | undefined {
        if (position % 4 || !this.contains(position, 4)) return;
        const distance = this.data.getUint32(position, true);
        const target = position + distance;
        if (distance < 4 || target % 4 || !this.contains(target, 4)) return;
        return target;
    }

    table(index: number, position: number, depth: number): boolean {
        if (depth >= 64 || this.remaining-- <= 0) return false;
        const base = this.follow(position);
        if (base === undefined) return false;

        // A shared vtable can be on either side of the table.
        const start = base - this.data.getInt32(base, true);
        if (start < 4 || start % 2 || !this.contains(start, 4)) return false;
        // The TypeScript runtime reads vtable lengths and field offsets as signed shorts.
        const length = this.data.getInt16(start, true);
        if (length < 4 || length % 2 || !this.contains(start, length)) return false;
        if (start < base + 4 && base < start + length) return false;
        const size = this.data.getUint16(start + 2, true);
        if (size < 4 || !this.contains(base, size)) return false;
        const slot = (offset: number) => offset < length ? this.data.getInt16(start + offset, true) : 0;

        for (const field of this.tables[index]) {
            const offset = slot(field.slot);
            if (offset >= size || (!offset && field.required)) return false;

            let child = field.table;
            if (field.union) {
                const tagOffset = slot(field.slot - 2);
                if (tagOffset && (tagOffset < 4 || tagOffset >= size)) return false;
                const tag = tagOffset ? this.data.getUint8(base + tagOffset) : 0;
                if (!tag) {
                    if (offset) return false;
                    continue;
                }
                child = field.union[tag];
                if (child === undefined || !offset) return false;
            }
            if (!offset) continue;
            if (offset < 4 || !this.value(field, child, base + offset, depth)) return false;
        }
        return true;
    }

    private value(field: Field, child: number | undefined, position: number, depth: number): boolean {
        let count = 1;
        if (field.vector) {
            const header = this.follow(position);
            if (header === undefined) return false;
            count = this.data.getUint32(header, true);
            position = header + 4;
        }
        if (field.size) {
            return position % field.align! === 0 && this.contains(position, count * field.size);
        }
        if (count > this.remaining || !this.contains(position, count * 4)) return false;
        this.remaining -= count;
        for (let idx = 0; idx < count; idx++, position += 4) {
            if (field.string) {
                const header = this.follow(position);
                if (header === undefined) return false;
                const end = header + 4 + this.data.getUint32(header, true);
                if (!this.contains(end, 1) || this.data.getUint8(end) !== 0) return false;
            } else if (child === undefined || !this.table(child, position, depth + 1)) {
                return false;
            }
        }
        return true;
    }
}
