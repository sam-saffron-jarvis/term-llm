import type { Message } from '../domain/types';
import { Icon } from './Icon';

/** Board posts from other swarm members, shown where they entered this member's conversation. */
export function SwarmMessageCard({ message }: { message: Message }) {
  const posts = message.swarmMessage?.posts || [];
  const senders = [...new Set(posts.map((post) => post.from))];
  return (
    <article
      class="message swarm-message"
      data-message-id={message.id}
      data-durable-id={message.durableRowId}
    >
      <div class="message-body">
        <div class="swarm-message-title">
          <Icon name="message-square-text" class="swarm-message-icon" />
          <span>
            {posts.length === 1 ? 'Swarm message' : `${posts.length} swarm messages`} from{' '}
            <strong>{senders.join(', ')}</strong>
          </span>
        </div>
        {posts.map((post) => (
          <div class="swarm-message-post" key={post.id}>
            {senders.length > 1 && <strong>{post.from}</strong>}
            <span>{post.text}</span>
          </div>
        ))}
      </div>
    </article>
  );
}
