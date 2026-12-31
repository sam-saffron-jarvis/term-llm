const tools = document.querySelector('.gallery-tools');
const search = tools.querySelector('input');
const categories = tools.querySelectorAll('button');
const picker = tools.querySelector('select');
const cards = [...document.querySelectorAll('.extension')].map(card => ({
  card,
  text: `${card.querySelector('h2').textContent} ${card.querySelector('p').textContent} ${card.dataset.keywords}`.toLowerCase(),
}));
const empty = document.querySelector('.gallery-empty');

function filter(category = picker.value) {
  picker.value = category;
  const words = search.value.trim().toLowerCase().split(/\s+/);
  let count = 0;
  for (const button of categories) button.setAttribute('aria-pressed', button.dataset.category === category);
  for (const { card, text } of cards) {
    card.hidden = (category && card.dataset.category !== category) || !words.every(word => text.includes(word));
    if (!card.hidden) count++;
  }
  empty.hidden = count !== 0;
  tools.querySelector('[role="status"]').textContent = `${count} ${count === 1 ? 'extension' : 'extensions'} found`;
  const url = new URL(location.href);
  for (const [key, value] of [['category', category], ['q', search.value.trim()]]) {
    if (value) url.searchParams.set(key, value);
    else url.searchParams.delete(key);
  }
  if (url.href !== location.href) history.replaceState(null, '', url);
}

const params = new URLSearchParams(location.search);
search.value = params.get('q') || '';
const initial = [...categories].find(button => button.dataset.category === params.get('category'));
filter(initial?.dataset.category || '');
tools.hidden = false;
picker.addEventListener('change', () => filter());
search.addEventListener('input', () => filter());
for (const button of categories) button.addEventListener('click', () => filter(button.dataset.category));
empty.querySelector('button').addEventListener('click', () => {
  search.value = '';
  filter('');
  search.focus();
});
