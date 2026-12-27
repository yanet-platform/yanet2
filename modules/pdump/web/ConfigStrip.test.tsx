import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import ConfigStrip from './ConfigStrip';

describe('capture limit display', () => {
    afterEach(cleanup);
    it.each([
        { rate: undefined, visible: false },
        { rate: 0n, visible: false },
        { rate: 1000n, visible: true },
    ])('shows a limit only when it is enabled: $rate', ({ rate, visible }) => {
        render(<ConfigStrip config={{ name: 'capture', config: { rate_pps: rate } }} isCapturing={false} isCaptureActive={false} packetCount={0} lostRecords={0n} ppsHistory={[]} onStartCapture={vi.fn()} onStopCapture={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} />);
        expect(screen.queryByText('Limit') !== null).toBe(visible);
    });

    it('displays the maximum supported rate exactly', () => {
        render(<ConfigStrip config={{ name: 'capture', config: { rate_pps: 1_000_000n } }} isCapturing={false} isCaptureActive={false} packetCount={0} lostRecords={0n} ppsHistory={[]} onStartCapture={vi.fn()} onStopCapture={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} />);
        expect(screen.getByText('1000000 pps')).toBeInTheDocument();
    });
});

describe('ring loss display', () => {
    afterEach(cleanup);

    it.each([
        { count: 0n, text: null },
        { count: 17n, text: '17' },
        { count: 2n ** 64n - 1n, text: (2n ** 64n - 1n).toLocaleString() },
    ])('shows the full positive count $count', ({ count, text }) => {
        render(
            <ConfigStrip config={{ name: 'capture' }} isCapturing={false} isCaptureActive={false}
                packetCount={0} lostRecords={count} ppsHistory={[]} onStartCapture={vi.fn()}
                onStopCapture={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} />
        );
        if (text === null) {
            expect(screen.queryByText('Ring loss')).toBeNull();
        } else {
            expect(screen.getByText('Ring loss').parentElement).toHaveTextContent(text);
        }
    });
});
