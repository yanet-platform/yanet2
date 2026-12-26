import { describe, expect, it } from 'vitest';
import { Builder } from 'flatbuffers';
import { AgentInfo, AgentInstanceInfo, InstanceInfo } from '@yanet/flatbuffers/controlplane/ynfb/v1';
import { computeAgentUsage, computeMemoryTotals } from './utils';

describe('Agent memory accounting', () => {
    it('retains a one-byte difference between two large counters across generations', () => {
        const limit = (1n << 64n) - 1n;
        const builder = new Builder();
        const attachment = (memory: bigint, free: bigint, generation: bigint) => {
            AgentInstanceInfo.startAgentInstanceInfo(builder);
            AgentInstanceInfo.addMemoryLimit(builder, memory);
            AgentInstanceInfo.addFreeBytes(builder, free);
            AgentInstanceInfo.addGeneration(builder, generation);
            return AgentInstanceInfo.endAgentInstanceInfo(builder);
        };
        const attachments = AgentInfo.createInstancesVector(builder, [
            attachment(limit, limit - 1n, limit),
            attachment(2n, 0n, 1n),
        ]);
        const agent = AgentInfo.createAgentInfo(builder, builder.createString('acl'), attachments);
        const agents = InstanceInfo.createAgentsVector(builder, [agent]);
        InstanceInfo.startInstanceInfo(builder);
        InstanceInfo.addAgents(builder, agents);
        builder.finish(InstanceInfo.endInstanceInfo(builder));

        const usage = computeAgentUsage(InstanceInfo.deserialize(builder.asUint8Array()));
        expect(usage.get('acl')).toMatchObject({ used: 3n, free: limit - 1n, gen: limit });
        expect(computeMemoryTotals(usage)).toMatchObject({ memUsed: 3n, memLimit: limit + 2n });
    });
});
