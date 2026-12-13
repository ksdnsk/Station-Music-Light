"""Refresh the small public ID/title snapshot on a development machine, not a station."""
import json
from pathlib import Path
from urllib.parse import urlencode
from urllib.request import urlopen


def fetch(url):
    with urlopen(url, timeout=20) as response:
        data = response.read(4 * 1024 * 1024 + 1)
    if len(data) > 4 * 1024 * 1024:
        raise ValueError('oversized response')
    return json.loads(data)


def track_ids():
    ids = set()
    for repo in ('fcensor-data/FkCensorData', 'Hazzz895/FckCensorData'):
        doc = fetch(f'https://raw.githubusercontent.com/{repo}/main/list_v2.json')
        for source in doc['sources']:
            for store in source['tracksStorages']:
                ids.update(store.get('tracks', {}))
                for entry in store.get('trackIds', []):
                    ids.add(str(entry['id'] if isinstance(entry, dict) else entry))
    # The catalog itself supplies names for its virtual recordings.
    return sorted(i for i in ids if i.isascii() and i.isdecimal() and len(i) < 12)


def metadata(ids):
    for start in range(0, len(ids), 100):
        batch = ids[start:start + 100]
        query = urlencode({'track-ids': ','.join(batch)})
        result = fetch('https://api.music.yandex.net/tracks?' + query)['result']
        if sorted(str(row['id']) for row in result) != batch:
            raise ValueError('incomplete metadata response')
        for row in result:
            if isinstance(row.get('available'), bool) and row.get('type') == 'music':
                yield str(row['id']), row


def write_titles(tracks, output):
    lines = []
    for key, row in sorted(tracks):
        if not row['artists'] or not row['title'] or '*' in row['title']:
            continue
        song = {'title': row['title'], 'artists': [{'name': a['name']} for a in row['artists']]}
        if row.get('version'):
            song['version'] = row['version']
        lines.append(f'  "{key}": ' + json.dumps(song, ensure_ascii=False))
    if not lines:
        raise ValueError('empty snapshot')
    output.write_text('{\n' + ',\n'.join(lines) + '\n}\n', encoding='utf-8')


def write_catalog(tracks, root):
    # Available tracks are candidates only when the player selected another
    # edition. Do not start them on an empty queue. Keep this table compact.
    lines = []
    for key, row in sorted(tracks.items()):
        if not row['available'] or not row['artists'] or not row['title']:
            continue
        fields = [key, row['title'], row.get('version') or '', *(a['name'] for a in row['artists'])]
        if any('\t' in f or '\r' in f or '\n' in f for f in fields):
            raise ValueError('invalid metadata field')
        lines.append('\t'.join(fields))
    if not lines:
        raise ValueError('no public track names')
    write_titles(((key, row) for key, row in tracks.items() if not row['available']),
                 root / 'recovery_titles.json')
    (root / 'edition_titles.tsv').write_text('\n'.join(lines) + '\n', encoding='utf-8')


if __name__ == '__main__':
    write_catalog(dict(metadata(track_ids())), Path(__file__).resolve().parents[1])
