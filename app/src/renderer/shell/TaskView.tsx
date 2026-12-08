import { useEffect, useState } from 'react';
import { RepoLabel } from './repos';
import { BaseRows, BaseWarning, useBaseDismissal } from './TaskBase';
import type { HoppBridge } from '../../shared/bridge';
import type { Artifact, ModelProfile, Project, Result, Task } from '../../shared/shell';
import { useModelCatalog } from '../data/hooks';
import { Dropdown } from '../ui/Dropdown';
import { profileEffortTag } from '../ui/effort';
import type { Session, StreamState } from '../../shared/types';
import { cleanError } from '../errors';
import { STARTING_GRACE_MS, taskSessions, toMs } from '../model/shellModel';
import type { Go, Panel, PipelinePanel } from './route';
import { ActionsMenu, ConfirmButton, TerminalArea, WorkView, type MenuItem } from './WorkView';
import { PipelineTaskView } from '../feed/PipelineTaskView';
import { findArtifact, latestByName } from '../feed/model';
import { useTaskFeed } from '../feed/useTaskFeed';
import { ArtifactsPanel } from '../artifacts/ArtifactsPanel';
import { ArtifactTile } from '../artifacts/Tile';
import '../feed/feed.css';

function when(ms: number): string {
  if (!ms) return '—';
  const d = new Date(ms > 1e12 ? ms : ms * 1000);
  return d.toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' });
}

// AddWorkers: more worker profiles for an active task, picked from the
// enabled profiles it does not have yet. The task's row updates by itself
// once the store changes.
function AddWorkers(props: { task: Task; shell: HoppBridge['shell'] }) {
  const { task, shell } = props;
  const [profiles, setProfiles] = useState<ModelProfile[]>([]);
  const [picked, setPicked] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const effortsFor = useModelCatalog(shell);
  useEffect(() => {
    let live = true;
    shell.listProfiles().then(
      (list) => live && setProfiles(list),
      () => live && setProfiles([]),
    );
    return () => {
      live = false;
    };
  }, [shell]);
  const options = profiles
    .filter((p) => p.enabled && !task.workerProfiles.includes(p.name))
    .map((p) => ({ value: p.name, label: p.name, tag: profileEffortTag(p, effortsFor(p.agent, p.model)) ?? undefined, hint: p.description || p.agent }));
  const add = async () => {
    setBusy(true);
    setError(null);
    try {
      const r = await shell.addTaskWorkers(task.id, picked);
      if (r.ok) setPicked([]);
      else setError(r.error.message);
    } catch (err) {
      setError(cleanError(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      <Dropdown multiple label="Add" testId="add-workers" options={options} empty="No other enabled profiles" value={picked} onChange={setPicked} disabled={busy} />
      {picked.length > 0 && (
        <button type="button" className="c-btn" data-testid="add-workers-confirm" disabled={busy} onClick={() => void add()}>
          Add {picked.length}
        </button>
      )}
      {error && (
        <span className="form-error" role="alert" data-testid="add-workers-error">
          ! {error}
        </span>
      )}
    </>
  );
}

export function TaskDetails(props: { task: Task; project?: Project; shell?: HoppBridge['shell'] }) {
  const { task } = props;
  const workers = task.workerProfiles.length ? task.workerProfiles.join(', ') : 'none';
  return (
    <dl className="details" data-testid="task-details">
      <dt>Project</dt>
      <dd>{props.project?.name ?? task.projectSlug}</dd>
      <dt>Task</dt>
      <dd className="brief">{task.brief}</dd>
      <dt>Session</dt>
      <dd className="mono">{task.sessionId}</dd>
      {props.project?.orchestratorRepo && (
        <>
          <dt>Repository</dt>
          <dd>
            <RepoLabel path={props.project.orchestratorRepo} />
          </dd>
        </>
      )}
      <dt>Folder</dt>
      <dd className="mono">{task.dir}</dd>
      {task.branch && (
        <>
          <dt>Branch</dt>
          <dd className="mono">{task.branch}</dd>
        </>
      )}
      <BaseRows task={task} project={props.project} />
      <dt>Orchestrator</dt>
      <dd>{task.orchestratorProfile}</dd>
      <dt>Workers</dt>
      <dd>
        {props.shell && task.status === 'active' ? (
          <span className="name-row">
            {workers}
            <AddWorkers task={task} shell={props.shell} />
          </span>
        ) : (
          workers
        )}
      </dd>
      {task.checkProfile && (
        <>
          <dt>Checks</dt>
          <dd data-testid="task-check-profile">{task.checkProfile}</dd>
        </>
      )}
      <dt>Started</dt>
      <dd>{when(task.createdAt)}</dd>
      {task.startedBy && (
        <>
          <dt>Started by</dt>
          <dd className="mono" data-testid="task-started-by">
            {task.startedBy}
          </dd>
        </>
      )}
      {task.status === 'finished' && (
        <>
          <dt>Finished</dt>
          <dd>{when(task.finishedAt)}</dd>
        </>
      )}
    </dl>
  );
}

export function TaskView(props: {
  bridge: HoppBridge;
  stream: StreamState;
  task: Task;
  project?: Project;
  sessions: Session[];
  waiting: number;
  panel: Panel;
  session?: string;
  // For a task with a pipeline: the right-hand panel, and the ask a
  // "Waiting for you" row points to.
  pipelinePanel?: PipelinePanel | null;
  focusAskId?: number;
  go: Go;
  refreshSession: (id: string) => void;
}) {
  const { task, bridge, go } = props;
  const shell = bridge.shell;
  const tree = taskSessions(task, props.sessions);
  const selectedId = props.session && tree.some((s) => s.id === props.session) ? props.session : task.sessionId;
  const selected = tree.find((s) => s.id === selectedId) ?? null;
  const [busy, setBusy] = useState(false);
  const dismissal = useBaseDismissal(task.id);
  const [error, setError] = useState<string | null>(null);
  const children = Math.max(0, tree.length - 1);
  const root = tree[0];
  const rootLive = !!root && (root.state === 'running' || root.state === 'spawning');
  const young = Date.now() - toMs(task.createdAt) < STARTING_GRACE_MS;

  const act = async (fn: () => Promise<Result<null>>, after?: () => void) => {
    setBusy(true);
    setError(null);
    try {
      const r = await fn();
      if (r.ok) after?.();
      else setError(r.error.message);
    } catch (err) {
      setError(cleanError(err));
    } finally {
      setBusy(false);
    }
  };
  const resume = () => void act(() => shell.resumeTask(task.id));

  const items: MenuItem[] = [];
  if (task.status === 'active') {
    items.push({
      label: 'Finish task',
      confirm: {
        text: `Finish ${task.title}? Its sessions stop and it moves to Recent; the worktree is kept.`,
        action: 'Finish',
      },
      run: () => void act(() => shell.finishTask(task.id)),
    });
  }
  // The store refuses to hide a running task: stop or finish it first.
  if (!rootLive) {
    items.push({
      label: 'Remove from list',
      confirm: { text: `Remove ${task.title} from the list?`, action: 'Remove' },
      run: () => void act(() => shell.hideTask(task.id), () => go({ k: 'newTask' })),
    });
  }
  const here = { k: 'task' as const, id: task.id, session: selectedId };
  items.push({
    label: 'Task details',
    run: () => go(task.pipeline ? { ...here, pipelinePanel: 'details' } : { ...here, panel: 'details' }),
  });

  // Stop or Resume, before Questions; Finish stays in the menu.
  let action: React.ReactNode = null;
  if (task.status === 'active' && rootLive) {
    action = (
      <ConfirmButton
        label="Stop"
        testId="task-stop"
        disabled={busy}
        confirm={{ text: `Stop ${task.title} and its child sessions (${children})?`, action: 'Stop' }}
        run={() => void act(() => shell.stopTask(task.id))}
      />
    );
  } else if (task.status === 'active' && (root || !young)) {
    action = (
      <button type="button" className="c-btn" disabled={busy} data-testid="task-resume" onClick={resume}>
        Resume
      </button>
    );
  }

  // A quiet word about the state of the task or the selected session.
  let status: string | null = null;
  let noTerminal: React.ReactNode = null;
  const isRoot = selectedId === task.sessionId;
  if (task.status === 'finished') {
    status = `Finished. The worktree is kept in ${task.dir}.`;
    noTerminal = 'This task is finished.';
  } else if (!root) {
    status = young ? 'Starting…' : `The daemon has no session ${task.sessionId}.`;
    noTerminal = young ? 'The terminal opens when the orchestrator is running.' : 'No terminal: the session is gone.';
  } else if (selected && selected.state === 'spawning') {
    status = 'Starting…';
    noTerminal = 'The terminal opens when the session is running.';
  } else if (selected && (selected.state === 'killed' || selected.state === 'done' || selected.state === 'errored')) {
    const word = selected.state === 'errored' ? 'failed' : selected.state === 'done' ? 'ended' : 'is stopped';
    status = isRoot ? (selected.state === 'errored' ? 'The orchestrator failed.' : word === 'is stopped' ? 'Stopped.' : 'Ended.') : `This session ${word}.`;
    noTerminal = 'No terminal: the session is not running.';
  } else if (selected && selected.activity === 'exited') {
    status = 'The agent exited. The terminal shows the shell it left.';
  }

  // A start that may be behind GitHub is said on the task screen itself,
  // on the second line with any error, only while it is there.
  const baseWarning = task.base?.warning && !dismissal.gone ? <BaseWarning task={task} project={props.project} onDismiss={dismissal.dismiss} /> : null;
  const errorLine = error && <span className="form-error" role="alert">! {error}</span>;
  const alert =
    baseWarning || errorLine ? (
      <>
        {baseWarning}
        {errorLine}
      </>
    ) : null;

  // A task with a pipeline: the feed in the center; stages, artifacts, the
  // terminal and the details open on the right (feed/PipelineTaskView).
  if (task.pipeline) {
    const pipelinePanel = props.pipelinePanel ?? null;
    return (
      <PipelineTaskView
        bridge={bridge}
        task={task}
        menu={<ActionsMenu items={items} />}
        action={action}
        terminal={
          <TerminalArea
            bridge={bridge}
            tree={tree}
            selectedId={selectedId}
            onSelect={(id) => go({ ...here, session: id, pipelinePanel })}
            attachable={!!selected && selected.state === 'running'}
            noTerminal={noTerminal}
          />
        }
        details={<TaskDetails task={task} project={props.project} shell={shell} />}
        status={
          status || alert ? (
            <>
              {alert}
              {status}
            </>
          ) : null
        }
        panel={pipelinePanel}
        onPanel={(p) => go({ ...here, pipelinePanel: p })}
        focusAskId={props.focusAskId}
      />
    );
  }

  return (
    <PlainTaskView
      bridge={bridge}
      stream={props.stream}
      task={task}
      title={task.title}
      tree={tree}
      selectedId={selectedId}
      onSelect={(id) => go({ k: 'task', id: task.id, panel: props.panel, session: id })}
      panel={props.panel}
      onPanel={(p) => go({ k: 'task', id: task.id, panel: p, session: selectedId })}
      menu={<ActionsMenu items={items} />}
      action={action}
      status={status}
      alert={alert}
      attachable={!!selected && selected.state === 'running'}
      noTerminal={noTerminal}
      details={<TaskDetails task={task} project={props.project} shell={shell} />}
      refreshSession={props.refreshSession}
    />
  );
}

// PlainTaskView: a task without a pipeline. The work view, plus the task's
// artifacts: an Artifacts column with the grid and the viewer, and under an
// ask the tiles of what it attaches.
function PlainTaskView(props: Omit<React.ComponentProps<typeof WorkView>, 'artifacts' | 'askAttachments'> & { task: Task }) {
  const { task, ...work } = props;
  const shell = props.bridge.shell;
  const { feed } = useTaskFeed(shell, task.id);
  const [viewing, setViewing] = useState<Artifact | null>(null);
  const open = (a: Artifact) => {
    setViewing(a);
    if (props.panel !== 'artifacts') props.onPanel('artifacts');
  };
  return (
    <WorkView
      {...work}
      onPanel={(p) => {
        // The header button opens the grid, not the artifact seen last.
        if (p === 'artifacts') setViewing(null);
        props.onPanel(p);
      }}
      artifacts={{
        count: latestByName(feed.artifacts).length,
        body: (
          <ArtifactsPanel
            shell={shell}
            pipeline={null}
            artifacts={feed.artifacts}
            asks={feed.asks}
            stageFilter=""
            onStageFilter={() => {}}
            viewing={viewing}
            onView={setViewing}
            onOpenSubmission={() => props.onPanel('questions')}
          />
        ),
      }}
      askAttachments={(refs) => {
        const tiles = refs.map((r) => findArtifact(feed.artifacts, r)).filter((a): a is Artifact => !!a);
        if (tiles.length === 0) return null;
        return (
          <div className="af-row">
            {tiles.map((a) => (
              <ArtifactTile key={a.id} shell={shell} artifact={a} onOpen={open} size="feed" />
            ))}
          </div>
        );
      }}
    />
  );
}
