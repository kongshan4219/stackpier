"""在临时目录中运行安装器的备份与回滚，不调用 systemd 或安装程序。"""

import json
from pathlib import Path
import shutil
import sys
import tempfile
from unittest.mock import Mock, patch


def test_backup(relative):
    program = Path(__file__).with_name('install.sh').read_text(encoding='utf8')
    definitions = program.split("<<'PYTHON'\n", 1)[1].split('\nparser = ', 1)[0]
    env = {}
    with patch.dict(sys.modules, fcntl=Mock(), pwd=Mock(), grp=Mock()):
        exec(definitions, env)

    def copy(*args):
        if args[0] == 'sync':
            return
        assert args[:3] == ('cp', '-a', '--reflink=auto')
        for src in args[3:-1]:
            dest = args[-1] / src.name if args[-1].is_dir() else args[-1]
            if src.is_dir():
                shutil.copytree(src, dest)
            else:
                shutil.copy2(src, dest)

    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp).resolve()
        data = root / 'data'
        data.mkdir()
        cfg = {} if not relative else {'artifact_dir': relative}
        templates = root / cfg.get('artifact_dir', 'data/artifacts')
        private = templates.with_name('.' + templates.name + '.stackpier')
        for folder in (templates, private):
            folder.mkdir(parents=True)
            (folder / 'file').write_bytes(b'original')
        (data / 'db').write_bytes(b'original')
        (root / 'config.json').write_text(json.dumps(cfg))
        for filename in ('stackpier', 'stackpier.service', 'VERSION', 'next'):
            (root / filename).write_text('v1.0.0')
        pending = root / '.pending-upgrade'
        env.update(ROOT=root, private_directory=lambda p: p.is_dir(), DATA=data, CONFIG=root / 'config.json', VERSION=root / 'VERSION',
                   UNIT=root / 'stackpier.service', PENDING=pending, unit_state=lambda: 'not-found',
                   mark_pending=lambda path: pending.write_text(path.name), finish_upgrade=Mock(),
                   write=lambda path, value, *args: path.write_text(value), run=copy,
                   systemctl=Mock(), start=Mock())
        env['upgrade']('v2.0.0', root / 'next')
        backup = root / 'backups' / pending.read_text()
        for folder in (templates, private):
            assert not (backup / folder.relative_to(root)).exists(), '模板或恢复记录被备份'
            (folder / 'file').write_bytes(b'updated')
        (data / 'db').write_bytes(b'updated')
        (data / 'new').touch()
        env['restore']()
        assert (data / 'db').read_bytes() == b'original'
        assert not (data / 'new').exists()
        assert (data / '.stackpier-restored').exists()
        for folder in (templates, private):
            assert (folder / 'file').read_bytes() == b'updated'


if __name__ == '__main__':
    for path in ('', 'data/nested/projects', 'separate'):
        test_backup(path)
