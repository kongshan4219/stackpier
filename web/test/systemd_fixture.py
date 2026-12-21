"""Model the Go driver's POSIX commands. Never execute incoming shell text."""
import asyncio
import hashlib
import json
import re
import shlex
import shutil
from pathlib import PurePosixPath

if not __debug__:
    raise RuntimeError("Loopback command and path validation requires assertions")


class SystemdHost:
    def __init__(self, host):
        self.host = host
        self.modes = {}
        self.verified = set()
        self.current = host

    def target(self, text):
        apps = getattr(self.host, 'apps', None)
        if not apps:
            return self.host
        for slug, app in apps.items():
            if re.search(r'(?:/workloads/|stackpier-)' + re.escape(slug) + r'(?:\b|$)', text):
                return app
        return self.host

    def local(self, name):
        app = self.target(name)
        path = PurePosixPath(name)
        assert path.is_absolute() and '..' not in path.parts and not set('\\:').intersection(name)
        if path.parent == PurePosixPath('/etc/systemd/system'):
            assert path.name in (app.unit.name, app.timer.name), name
            result = app.root / path.name
        elif path.is_relative_to('/tmp'):
            result = self.host.root / path.relative_to('/')
        else:
            result = app.dir / path.relative_to('/opt/stackpier/workloads/' + app.dir.name)
        assert result.resolve().is_relative_to(app.root.resolve())
        return result

    async def respond(self, process, cmd):
        args = shlex.split(cmd)
        assert args[-3:-1] == ['sh', '-c']
        script = args[-1]
        app = self.target(script)
        if script == 'systemctl daemon-reload':
            app = self.current
        if getattr(self.host, 'username', 'root') != 'root':
            login = script.startswith(('stage=', 'rm -f -- /tmp/', "rm -f -- '/tmp/"))
            assert ('sudo' in args[:-3]) != login
        try:
            output = await self.command(app, script, process)
            if output:
                process.stdout.write(output + '\n')
            process.exit(0)
        except ConnectionAbortedError:
            process.channel.abort()
        except (OSError, app.runtime.Refused):
            process.exit(1)

    async def command(self, app, script, process):
        local = self.local
        first = script.splitlines()[0]
        args = shlex.split(first)
        op = args[0]
        if script == 'id -u':
            return '0'
        if script == 'cat /proc/self/mountinfo':
            return '1 0 8:1 / / rw - ext4 /dev/test rw'
        if script.startswith('for p in '):
            if '/workloads/' in first:
                self.current = app
                await self.inspect(app)
            return '\n'.join('DIR|' + p + '|0|755' for p in shlex.split(first.split(';')[0])[3:])
        if op.startswith('p='):
            p = local(op[2:])
            if p.is_symlink():
                return 'LINK'
            if not p.exists():
                return 'NONE'
            if p.is_dir():
                return 'DIR'
            return 'FILE' if p.is_file() and p.stat().st_nlink == 1 else 'UNSAFE'
        if op.startswith('dir='):
            folder = local(op[4:])
            if folder == app.dir:
                await app.before_inventory()
            lines = []
            for p in folder.iterdir():
                if 'basename "$p"' in script and 'printf' not in script:
                    lines.append(p.name)
                elif p.is_symlink():
                    lines.append('LINK|' + p.name)
                elif p.is_dir():
                    lines.append(f'DIR|{p.name}|755')
                else:
                    lines.append(f'FILE|{p.name}|{self.modes.get(p, "644")}|{p.stat().st_nlink}')
            return '\n'.join(lines)
        if op.startswith('stage='):
            stage = local(op[6:])
            marker = local(shlex.split(script.splitlines()[1])[0][7:])
            assert re.fullmatch(r'/tmp/stackpier-stage-[0-9a-f-]+', op[6:])
            if stage.is_symlink() or marker.is_symlink():
                raise OSError
            if stage.exists():
                assert marker.parent == stage and marker.read_bytes() == b''
                assert all(f == marker or re.fullmatch('[0-9a-f]{64}', f.name) for f in stage.iterdir())
                if 'if [ "1" = "1" ]' in script:
                    shutil.rmtree(stage)
            return
        if op == 'systemctl':
            if args[1] == 'stop':
                await app.before_stop()
            return self.systemctl(app, args)
        if op in ('journalctl', 'systemd-analyze'):
            if op == 'journalctl' and app.fault == 'hold_logs':
                app.fault = None
                app.log_started.set()
                await asyncio.wait_for(app.allow_logs.wait(), 10)
            result = app.run_tool(args)
            if result.returncode:
                raise OSError
            return getattr(result, 'stdout', b'').decode()
        if op == 'mkdir':
            if '-p' in args:
                app.calls.append('establish')
                app.dir.parent.mkdir(parents=True, exist_ok=True)
                if app.fault == 'before_move':
                    await self.pause(app)
                    raise OSError
                app.make_root()
            else:
                for part in script.split(' && '):
                    local(shlex.split(part)[-1]).mkdir()
            return
        if op == 'install':
            return await self.install(app, args, process)
        p = local(args[-1])
        if op == 'cat':
            return p.read_text(encoding='utf8')
        if op == 'sha256sum':
            if args[-1].startswith('/tmp/') and p not in self.verified:
                self.verified.add(p)
                await self.current.verify_file(p)
            return hashlib.sha256(p.read_bytes()).hexdigest() + '  ' + args[-1]
        if op == 'chmod':
            self.modes[p] = args[1].lstrip('0')
        elif op == 'test':
            if not p.is_file() or not int(self.modes.get(p, '644'), 8) & 0o111:
                raise OSError
        elif op == 'rmdir':
            p.rmdir()
            if p == app.dir:
                self.removed(app)
        elif op == 'rm':
            if '-rf' in args:
                assert p == app.dir
                shutil.rmtree(p)
            else:
                p.unlink(missing_ok=True)
                self.modes.pop(p, None)
                if p == app.dir / 'state/version.json' and app.fault == 'lost_keep':
                    self.removed(app)
        else:
            raise AssertionError(op)

    async def inspect(self, app):
        if hasattr(self.host, 'trace'):
            self.host.trace.append((app.dir.name, 'inspect'))
        if getattr(self.host, 'hold_check', False):
            self.host.hold_check = False
            self.host.checking.set()
            await asyncio.wait_for(self.host.resume.wait(), 15)
        if app.fault in ('disconnected', 'refresh_offline'):
            if app.fault == 'refresh_offline':
                app.refresh_failed.set()
            app.fault = 'refresh_offline'
            raise OSError

    def systemctl(self, app, args):
        action = args[1]
        unit = app.timer if args[-1].endswith('.timer') else app.unit
        if action == 'show':
            if '--value' in args:
                return 'no'
            state, enabled = app.runtime.system('status', unit)
            if state == 'absent':
                return f'Id={unit.name}\nLoadState=not-found'
            active = 'active' if state == 'running' else 'inactive'
            flag = 'enabled' if enabled else 'disabled'
            return (f'Id={unit.name}\nLoadState=loaded\nActiveState={active}\n'
                    f'FragmentPath=/etc/systemd/system/{unit.name}\nUnitFileState={flag}')
        app.runtime.system('reload' if action == 'daemon-reload' else action, unit)
        if action == 'disable' and unit == app.timer and app.fault == 'paused_change':
            app.fault = None
            (app.dir / 'project/bin/new-after-pause').write_bytes(b'new')

    async def pause(self, app):
        app.fault = None
        app.sync_started.set()
        await asyncio.wait_for(app.allow_sync.wait(), 15)

    def removed(self, app):
        app.calls.append('remove')
        if hasattr(self.host, 'trace'):
            self.host.trace.append((app.dir.name, 'remove'))
        if app.fault in ('lost_remove', 'lost_keep'):
            app.fault = None
            raise ConnectionAbortedError

    async def install(self, app, args, process):
        src = self.local(args[5])
        dest = self.local(args[args.index('-Tf') + 3])
        assert hashlib.sha256(src.read_bytes()).hexdigest() == args[args.index('=') + 1]
        state = dest.parent == app.dir / 'state'
        data = json.loads(src.read_bytes()) if state else src
        if args[5].startswith('/tmp/.stackpier-upload-'):
            index = args.index('rm')
            assert args[index:index + 5] == ['rm', '-f', '--', args[5], '&&']
            assert index < args.index('mv')
            if not state:
                # Preserve the installed bytes until atomic replacement.
                data = src.read_text(encoding='utf8')
            src.unlink()
        if state and dest.name == 'sync-plan.json':
            await app.before_plan(data)
            if app.fault == 'hold':
                await self.pause(app)
                if process.stdout.is_closing():
                    return
        if state and dest.name == 'release.json':
            app.calls.append('publish')
        app.runtime.atomic(dest, data, int(args[2], 8))
        self.modes[dest] = args[2].lstrip('0')
        if not state:
            return
        if dest.name == 'identity.json' and app.fault == 'after_move':
            await self.pause(app)
        if dest.name == 'sync-plan.json' and app.fault == 'sync':
            app.fault = None
            raise OSError
        if dest.name == 'release.json':
            await app.after_release()
            if app.fault in ('receipt', 'disconnect'):
                app.fault = 'disconnected' if app.fault == 'disconnect' else None
                raise ConnectionAbortedError
