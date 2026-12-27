import { Builder } from 'flatbuffers';
import { Record, RecordBatch, RecordMeta } from '@yanet/flatbuffers/objects/ring/controlplane/ringfb/v1';

interface Capture {
    data?: Uint8Array;
    timestamp?: bigint;
    packetLen?: number;
    lostBefore?: bigint;
}

/** Build one binary batch for the ring client and pdump capture tests. */
export const encodeBatch = (...records: Capture[]): Uint8Array => {
    const builder = new Builder();
    const offsets = records.map(({ data = new Uint8Array(), timestamp = 0n, packetLen = data.length, lostBefore = 0n }) => {
        const payload = Record.createDataVector(builder, data);
        Record.startRecord(builder);
        Record.addData(builder, payload);
        Record.addLostBefore(builder, lostBefore);
        Record.addMeta(builder, RecordMeta.createRecordMeta(builder, timestamp, data.length, packetLen, 1, 2, 4, 5));
        return Record.endRecord(builder);
    });
    const vector = RecordBatch.createRecordsVector(builder, offsets);
    builder.finish(RecordBatch.createRecordBatch(builder, vector));
    return builder.asUint8Array();
};
