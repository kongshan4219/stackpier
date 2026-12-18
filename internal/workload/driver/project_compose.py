"""Compose extension embedded before project_remote.py on the SSH channel."""

import contextlib

SOCKET = 'unix:///var/run/docker.sock'
PROJECT_LABEL = 'com.docker.compose.project'
OWNER_LABEL = 'io.stackpier.workload'


def docker(args, reason='docker_unavailable', service='', output=True, tail=False):
    # Do not forward SSH environment variables, CLI diagnostic output or build
    # output. Even config errors can contain interpolated secret values.
    with tempfile.TemporaryFile() if tail else contextlib.nullcontext() as sink:
        try:
            proc = subprocess.run(['docker', '--host', SOCKET, *args], cwd='/',
                                  env={'PATH': '/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin'}, stdin=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                  stdout=sink if tail else subprocess.PIPE if output else subprocess.DEVNULL)
        except OSError:
            raise Refused('docker_unavailable')
        if proc.returncode:
            raise Refused(reason, service=service)
        if tail:
            sink.seek(max(0, sink.tell() - 512 * 1024))
            return sink.read().decode(errors='replace')
        return proc.stdout.decode() if output else ''


def project_args(q):
    return ['compose', '-p', 'stackpier-' + q['Identity']['slug']]


def file_args(q, directory, rel, env):
    file = safe_path(directory, rel)
    if kind(file) != 'file':
        raise Refused('compose_config', rel)
    args = [*project_args(q), '--project-directory', str(file.parent)]
    default = file.parent / '.env'
    if kind(default) == 'file':
        args.extend(['--env-file', str(default)])
    return [*args, '--env-file', str(env), '-f', str(file)]


def engine(q):
    bound = q['Compose']['Engine']
    ident = docker(['info', '--format', '{{.ID}}']).strip()
    if not ident or '\n' in ident or (bound['ID'] or bound['Endpoint']) and bound != dict(Endpoint=SOCKET, ID=ident):
        raise Refused('docker_unavailable')
    version = docker(['compose', 'version', '--short']).strip().lstrip('v').split('.')[0]
    if not version.isdigit() or int(version) < 2:
        raise Refused('docker_unavailable')
    return dict(Endpoint=SOCKET, ID=ident)


def bind_paths(root, plan, create=False):
    missing = set()
    managed = root.parent.parent
    mounts = None
    for bind in plan.get('Binds') or []:
        rel = bind['Source']
        if bind['Managed']:
            continue
        certificate = False
        if bind['External']:
            dest = Path(rel)
            base = Path(managed.anchor)
            if dest.anchor != managed.anchor or dest == managed or dest in managed.parents:
                raise Refused('invalid_bind', rel)
            if managed in dest.parents:
                if (dest.parent != managed / 'cert' or bind.get('ReadOnly') is not True
                        or not re.fullmatch(r'[a-z0-9_][a-z0-9._-]{0,254}', dest.name)
                        or dest.name.endswith('.') or re.match(r'(con|aux|prn|nul|com[1-9]|lpt[1-9])($|\.)', dest.name)):
                    raise Refused('invalid_bind', rel)
                certificate = True
                if mounts is None:
                    mounts = set(host_mounts())
                if dest.parent in mounts or dest in mounts or any(dest in m.parents for m in mounts):
                    raise Refused('mount_boundary', rel)
        else:
            base, dest = root / 'project', root / 'project' / rel
        here = base
        for part in dest.relative_to(base).parts:
            if part in ('.', '..'):
                raise Refused('invalid_bind', rel)
            here = here / part
            typ = kind(here)
            if typ == 'file' and (here != dest or certificate):
                raise Refused('invalid_bind', rel)
            if typ is None:
                if bind['External'] or not bind['Create']:
                    raise Refused('invalid_bind', rel)
                missing.add(here.relative_to(base).as_posix())
    if create:
        if missing - set(plan['Create'] or []):
            raise Refused('preview_stale')
        for rel in sorted(missing):
            safe_path(root / 'project', rel).mkdir(mode=0o755)
    return sorted(missing)


def docker_rows(raw):
    if raw.lstrip().startswith('['):
        return json.loads(raw)
    return [json.loads(line) for line in raw.splitlines() if line.strip()]


def inspect_container(q, raw, service, cid):
    cfg, state = raw['Config'], raw['State']
    labels = cfg['Labels']
    c = q['Compose']
    # The private -f path identifies newly created replicas without changing
    # the service config hash (an ever-changing task label would force recreation).
    override = labels.get('com.docker.compose.project.config_files', '').split(',')[-1]
    fresh = c['Pending'] and re.fullmatch(r'/tmp/stackpier-labels-' + re.escape(c['Pending']) +
                                          r'-[a-z0-9_]+/labels\.json', override)
    if (raw['Id'] != cid or labels.get(PROJECT_LABEL) != project_args(q)[-1]
            or labels.get('com.docker.compose.service') != service
            or labels.get('com.docker.compose.oneoff', '').lower() != 'false'
            or labels.get(OWNER_LABEL) != q['Identity']['workload_id']
            or cid not in (c['Known']['IDs'] or []) and not fresh):
        raise Refused('unverified_ownership')
    health = (state.get('Health') or {}).get('Status')
    if health not in ('starting', 'healthy', 'unhealthy'):
        test = (cfg.get('Healthcheck') or {}).get('Test')
        health = 'none' if not cfg.get('Healthcheck') or test == ['NONE'] else None
    status = state['Status']
    code = state.get('ExitCode') if status == 'exited' else None
    result = dict(id=cid, image=raw['Image'], name=raw['Name'].lstrip('/'), state=status, health=health, exit_code=code)
    if code == 0 and service in (c['Known']['Completed'] or []):
        result['completed'] = True
    return result


def mount_evidence(raw, service):
    # Pin each replica's actual sources, including anonymous volumes. Only
    # the digest crosses the SSH boundary for binds and other host paths.
    evidence = []
    targets = set()
    for m in raw['Mounts']:
        typ, dest, rw = m['Type'], m['Destination'], m['RW']
        source = m.get('Name') if typ == 'volume' else m.get('Source', '')
        if (not typ or not dest or dest in targets or not isinstance(rw, bool)
                or not isinstance(source, str) or typ in ('bind', 'volume') and not source):
            raise Refused('volume_mismatch', service=service)
        targets.add(dest)
        evidence.append((service, raw['Id'], dest, typ, source, rw))
    return evidence


def compose_view(q, root, site):
    c, project = q['Compose'], project_args(q)[-1]
    binding = engine(q)
    selector = ['--filter', 'label=' + PROJECT_LABEL + '=' + project]
    ids = set(docker(['ps', '-aq', '--no-trunc', *selector]).split())
    networks = sorted(docker(['network', 'ls', '-q', '--no-trunc', *selector]).split())
    # A lost full-removal receipt can leave volumes by design. A new
    # deployment still requires an entirely unoccupied project namespace.
    reconcile = q['Op'] == 'inspect' and q.get('Mode') == 'reconcile_removal'
    if not site['exists'] and (ids or networks or (not reconcile and docker(['volume', 'ls', '-q', *selector]).strip())):
        raise Refused('namespace_occupied')
    for nid in networks:
        if not re.fullmatch('[0-9a-f]{64}', nid):
            raise Refused('unverified_ownership')
        net, = json.loads(docker(['network', 'inspect', nid]))
        labels = net['Labels']
        if (net['Id'] != nid or labels.get(PROJECT_LABEL) != project
                or labels.get(OWNER_LABEL) != q['Identity']['workload_id']
                or nid not in (c['Known']['Networks'] or []) and not c['Pending']):
            raise Refused('unverified_ownership')
    proof = dict(c['Known'], IDs=[], Networks=networks)
    groups = {name: [] for name in proof['Services'] or []}
    mounts, evidence = [], []
    if ids:
        rows = docker_rows(docker([*project_args(q), 'ps', '--all', '--no-trunc', '--format', 'json']))
        for row in rows:
            cid, service = row['ID'], row['Service']
            if (row['Project'] != project or cid not in ids or not re.fullmatch('[0-9a-f]{64}', cid)
                    or not re.fullmatch('[a-zA-Z0-9_][a-zA-Z0-9_.-]*', service)):
                raise Refused('unverified_ownership')
            ids.remove(cid)
            raw, = json.loads(docker(['container', 'inspect', cid]))
            if raw['Config']['Labels'].get('com.docker.compose.oneoff', '').lower() == 'true':
                if c['Candidate'] or q['Op'] not in ('inspect', 'logs'):
                    raise Refused('unverified_ownership')
                continue
            item = inspect_container(q, raw, service, cid)
            if q['Op'] == 'logs':
                # Also cover credentials supplied by service env_file or image
                # defaults. Do not send container configuration to the manager.
                for pair in raw['Config'].get('Env') or []:
                    value = pair.partition('=')[2]
                    if value:
                        q.setdefault('_redact', set()).add(value)
            proof['IDs'].append(cid)
            groups.setdefault(service, []).append(item)
            evidence.extend(mount_evidence(raw, service))
            for mount in raw['Mounts']:
                if mount['Type'] == 'volume':
                    mounts.append(dict(ContainerID=cid, Name=mount['Name'], Destination=mount['Destination'],
                                       ReadOnly=not mount['RW']))
            if q.get('_verify'):
                verify_container(q, raw, service)
        if ids:
            raise Refused('unverified_ownership')
    proof['IDs'].sort()
    proof['MountSHA'] = hashlib.sha256(json.dumps(sorted(evidence), separators=(',', ':')).encode()).hexdigest()
    if q['Op'] in ('start', 'restart') and proof['IDs'] != sorted(c['Known']['IDs'] or []):
        raise Refused('release_unverified')
    services = [dict(service=k, containers=sorted(v, key=lambda i: i['name'])) for k, v in sorted(groups.items())]
    replicas = [item for group in groups.values() for item in group]
    live = [item for item in replicas if item['state'] == 'running']
    if not replicas:
        status = 'absent'
    elif not live and all(item['state'] in ('created', 'exited') for item in replicas):
        status = 'stopped' if all(not item['exit_code'] for item in replicas) or q.get('Desired') == 'stopped' else 'failed'
    elif (live and all(groups.values()) and
          all(i.get('completed') or i['state'] == 'running' and i['health'] != 'unhealthy' for i in replicas)):
        status = 'running'
    else:
        status = 'failed'
    site['unit_state'] = status
    site['compose'] = dict(Engine=binding, Proof=proof, Services=services, Mounts=mounts)
    if c['Candidate'] and q['Op'] in ('inspect', 'images', 'publish'):
        site['compose']['Create'] = bind_paths(root, c['Candidate'])
    return site


def compose_config(q, directory, env):
    plan = q['Compose']['Candidate']
    args = file_args(q, directory, plan['File'], env)
    model = json.loads(docker([*args, 'config', '--format', 'json'], 'compose_config'))
    services = model['services']
    if sorted(services) != plan['Services'] or model['name'] != project_args(q)[-1]:
        raise Refused('compose_config')
    expected = {(b['Service'], b['Target']): b for b in plan['Binds'] or []}
    for name, service in services.items():
        build, approved = service.get('build'), plan['Builds'].get(name)
        if bool(build) != bool(approved) or service.get('volumes_from'):
            raise Refused('compose_config', service=name)
        if build:
            context = directory / approved['Context']
            if Path(build['context']) != context or build.get('additional_contexts'):
                raise Refused('compose_config', service=name)
            if approved['Dockerfile']:
                dockerfile = context / build.get('dockerfile', 'Dockerfile')
                if Path(os.path.normpath(dockerfile)) != directory / approved['Dockerfile']:
                    raise Refused('compose_config', service=name)
            elif not build.get('dockerfile_inline'):
                raise Refused('compose_config', service=name)
        for mount in service.get('volumes', []):
            if mount['type'] == 'bind':
                b = expected.pop((name, mount['target']), None)
                if not b or Path(mount['source']) != directory / b['Source']:
                    raise Refused('invalid_bind', service=name)
                if b['ReadOnly'] and mount.get('read_only') is not True:
                    raise Refused('invalid_bind', service=name)
                if b['Create'] and (mount.get('bind') or {}).get('create_host_path') is False:
                    raise Refused('invalid_bind', service=name)
    if expected:
        raise Refused('compose_config')
    return args, model


def image_id(q, name, service):
    image = service.get('image') or project_args(q)[-1] + '-' + name
    result = docker(['image', 'inspect', '--format', '{{.Id}}', '--', image], 'image_mismatch', name).strip()
    if not re.fullmatch('sha256:[a-f0-9]{64}', result):
        raise Refused('image_mismatch', service=name)
    return result


def prepare_images(q, root, site):
    stage = Path(q['Stage'])
    with tempfile.TemporaryDirectory(prefix='stackpier-compose-') as tmp:
        directory = Path(tmp) / 'project'
        directory.mkdir()
        for entry in sorted(q['Manifest']['entries'], key=lambda e: e['path']):
            dest = safe_path(directory, entry['path'])
            if entry['type'] == 'directory':
                dest.mkdir()
            else:
                h = entry['sha256']
                src = staged(stage, h) if kind(stage / h) else safe_path(root / 'project', entry['path'])
                if kind(src) != 'file':
                    raise Refused('transfer_mismatch', entry['path'])
                atomic(dest, src, entry['mode'], h)
        env = Path(tmp) / '.env'
        atomic(env, q['Env'])
        args, model = compose_config(q, directory, env)
        services = model['services']
        images, completed = {}, set()
        for name, svc in sorted(services.items()):
            if svc.get('build'):
                docker([*args, 'build', name], 'build_failed', name, output=False)
            elif svc.get('pull_policy') != 'never':
                policy = ['--policy', 'missing'] if not svc.get('pull_policy') else []
                docker([*args, 'pull', *policy, name], 'pull_failed', name, output=False)
            images[name] = image_id(q, name, svc)
            completed.update(dep for dep, rule in svc.get('depends_on', {}).items()
                             if rule['condition'] == 'service_completed_successfully')
        # A later build or pull may have retagged a previously prepared image.
        for name, svc in services.items():
            if image_id(q, name, svc) != images[name]:
                raise Refused('image_mismatch', service=name)
        if engine(q) != site['compose']['Engine']:
            raise Refused('docker_unavailable')
        site['compose']['Images'] = images
        site['compose']['Proof']['Completed'] = sorted(completed)
        site['compose']['Volumes'] = volume_uses(model)
    return site


def volume_uses(model):
    return [dict(LogicalName=k, ActualName=v['name'], External=bool(v.get('external')))
            for k, v in sorted(model.get('volumes', {}).items())]


def verify_container(q, raw, name):
    model = q['_verify']
    if raw['Image'] != q['Release']['service_image_ids'].get(name):
        raise Refused('image_mismatch', service=name)
    svc = model['services'][name]
    if q['Desired'] == 'stopped':
        policy = raw['HostConfig']['RestartPolicy']
        declared = (svc.get('restart') or 'no').split(':')
        restart = svc.get('deploy', {}).get('restart_policy') or {}
        condition = restart.get('condition')
        expected = {'none': 'no', 'any': 'always', 'on-failure': 'on-failure'}.get(condition, declared[0])
        attempts = restart.get('max_attempts', declared[1] if len(declared) == 2 else 0)
        if (raw['State']['Status'] not in ('created', 'exited') or (policy['Name'] or 'no') != expected
                or int(attempts) != policy['MaximumRetryCount']):
            raise Refused('restart_policy_mismatch', service=name)
    actual = {m['Destination']: m for m in raw['Mounts']}
    for v in svc.get('volumes', []):
        if v['type'] not in ('bind', 'volume'):
            continue
        mount = actual.pop(v['target'], {})
        if mount.get('Type') != v['type'] or mount['RW'] == bool(v.get('read_only')):
            raise Refused('volume_mismatch', service=name)
        if v['type'] == 'bind':
            if mount['Source'] != v['source']:
                raise Refused('volume_mismatch', service=name)
        elif v.get('source') and mount['Name'] != model['volumes'][v['source']]['name']:
            raise Refused('volume_mismatch', service=name)
    # An image may declare anonymous volumes. Unaccounted bind mounts or
    # inherited named volumes must not silently become part of this release.
    for m in actual.values():
        if m['Type'] == 'volume' and not re.fullmatch('[0-9a-f]{64}', m['Name']):
            raise Refused('volume_mismatch', service=name)
        if m['Type'] == 'bind' and not any(m['Destination'] == x.get('target', x.get('source'))
                                          for x in svc.get('configs', []) + svc.get('secrets', [])):
            raise Refused('volume_mismatch', service=name)


def running(site):
    return any(c['state'] not in ('created', 'exited') for s in site['compose']['Services'] for c in s['containers'])


def publish_compose(q, root, unit, site):
    plan = q['Compose']['Candidate']
    project = root / 'project'
    if site['plan'] or not site['manifest'] or not matches(project, site['manifest']['entries']):
        raise Refused('verification_failed')
    publish_file(root / '.env', q['Env'], 0o600, 'env_write_failed')
    args, model = compose_config(q, project, root / '.env')
    if volume_uses(model) != (q['Compose']['Volumes'] or []):
        raise Refused('volume_mismatch')
    for name, svc in model['services'].items():
        if image_id(q, name, svc) != q['Release']['service_image_ids'][name]:
            raise Refused('image_mismatch', service=name)
    bind_paths(root, plan, create=True)
    before = compose_view(q, root, site)
    if q['Desired'] == 'stopped' and running(before):
        raise Refused('stop_failed')
    orphans = {c['id'] for s in before['compose']['Services'] if s['service'] not in plan['Services']
               for c in s['containers']}
    if orphans - set(plan['Remove'] or []):
        raise Refused('preview_stale')
    # Keep ownership labels and creation guards out of the user's files.
    owner = q['Identity']['workload_id']
    labels = {OWNER_LABEL: owner}
    overlay = dict(services={k: dict(labels=labels) for k in model['services']})
    # Sources have already been checked/created under the reviewed plan.
    # Even a short bind must not recreate a disappearing external directory.
    for name, svc in model['services'].items():
        binds = [dict(v, target=v['target'].replace('$', '$$'), source=v['source'].replace('$', '$$'),
                      bind=dict(v.get('bind') or {}, create_host_path=False))
                 for v in svc.get('volumes', []) if v['type'] == 'bind']
        if binds:
            overlay['services'][name]['volumes'] = binds
    networks = {k: dict(labels={OWNER_LABEL: owner}) for k, v in model.get('networks', {}).items()
                if not v.get('external')}
    if networks:
        overlay['networks'] = networks
    with tempfile.TemporaryDirectory(prefix='stackpier-labels-' + q['Release']['task_id'] + '-') as tmp:
        override = Path(tmp) / 'labels.json'
        atomic(override, overlay)
        active = q['Desired'] == 'running'
        opts = ['-d' if active else '--no-start', '--no-build', '--pull', 'never', '--remove-orphans']
        if active:
            opts.extend(['--wait', '--wait-timeout', str(q['Compose']['Wait'])])
        docker([*args, '-f', str(override), 'up', *opts], 'compose_up', output=False)
    q['_verify'] = model
    ready = compose_view(q, root, inspect(root, unit, q['Identity']))
    # A replica can exit or restart between Compose --wait and inspection.
    if active:
        for service in ready['compose']['Services']:
            for item in service['containers']:
                if not item.get('completed') and (item['state'] != 'running' or item['health'] not in ('healthy', 'none')):
                    raise Refused('compose_up', service=service['service'])
    if ready['unit_state'] != q['Desired']:
        raise Refused('compose_up')
    if ({s['service'] for s in ready['compose']['Services'] if s['containers']} != set(model['services'])
            or ready['env_sha'] != hashlib.sha256(q['Env'].encode()).hexdigest()
            or not matches(project, ready['manifest']['entries'])):
        raise Refused('release_unverified')
    publish_file(root / 'state/release.json', q['Release'], 0o600, 'receipt_write_failed')
    ready['release'] = q['Release']
    return ready


def compose_control(q, root, unit, site):
    op, c = q['Op'], q['Compose']
    args = project_args(q)
    if op == 'logs':
        service = c['Filter']
        if service and service not in [s['service'] for s in site['compose']['Services']]:
            raise Refused('invalid_service')
        if not site['exists'] or not site['compose']['Proof']['IDs']:
            raise Refused('unverified_ownership')
        text = docker([*args, 'logs', '--no-color', '--tail', str(q['Lines'])] +
                      ([service] if service else []), 'logs_failed', tail=True)
        secrets = sorted(q.get('_redact', ()), key=len, reverse=True)
        for secret in secrets:
            text = text.replace(secret, '***')
        return {'logs': text.encode()[-524288:].decode(errors='ignore')}
    if op == 'images':
        return prepare_images(q, root, site)
    if op == 'publish':
        return publish_compose(q, root, unit, site)
    if op in ('pause', 'stop'):
        if running(site):
            docker([*args, 'stop'], 'stop_failed', output=False)
    elif op in ('start', 'restart'):
        # Use the publication proof, never a status refresh or an edited
        # Compose file. This also covers a resume after an aborted sync.
        proof = site['compose']['Proof']
        if proof['IDs'] != sorted(c['Known']['IDs'] or []) or proof['MountSHA'] != c['Known']['MountSHA']:
            raise Refused('volume_mismatch')
        args = file_args(q, root / 'project', c['Known']['File'], root / '.env')
        docker([*args, op], 'control_failed', output=False)
    elif op in ('down', 'remove'):
        full = q['Mode'] == 'full'
        removal_inventory(root, site, full)
        occupied = site['compose']['Proof']['IDs'] or site['compose']['Proof']['Networks']
        if op == 'down':
            if occupied:
                docker([*args, 'down', '--remove-orphans'], 'down_failed', output=False)
        else:
            if occupied:
                raise Refused('unverified_ownership')
            remove_files(root, site, full)
            return inspect(root, unit, q['Identity'])
    else:
        raise Refused('unsupported_operation')
    result = compose_view(q, root, inspect(root, unit, q['Identity']))
    if op in ('pause', 'stop') and running(result):
        raise Refused('stop_failed')
    return result
