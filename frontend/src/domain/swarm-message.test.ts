import { expect, it } from 'vitest';
import type { Message } from './types';
import { convertServerMessages, mergeDurableProjection } from './transcript';

const swarm_message = { to: 'b01', posts: [{ id: 7, from: 'b31', text: 'b01: ready' }] };
const live: Message = {
  id: 'r1:intent:swarm_b01_1',
  role: 'swarm-message',
  content: 'Swarm message from b31',
  swarmMessage: swarm_message,
  clientMessageId: 'swarm_b01_1',
  responseId: 'r1',
  created: 1,
};

it('replaces the live swarm card with its saved row', () => {
  const saved = convertServerMessages([
    {
      id: 5,
      sequence: 5,
      role: 'swarm-message',
      created_at: 1,
      client_message_id: 'swarm_b01_1',
      response_id: 'r1',
      parts: [{ type: 'swarm_message', text: 'Swarm message from b31', swarm_message }],
    },
  ]);
  expect(saved).toHaveLength(1);
  expect(saved[0]).toMatchObject({ role: 'swarm-message', swarmMessage: swarm_message });
  const merged = mergeDurableProjection(saved, [live]);
  expect(merged.filter((message) => message.role === 'swarm-message')).toHaveLength(1);
});
