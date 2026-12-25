// ShellService implements the shell layer for the page: projects, tasks and
// long-lived agents on top of the daemon, the tool catalog and git. The store
// keeps only what the daemon cannot know; a task's state on screen comes from
// its sessions.
import { existsSync } from 'node:fs';
import { copyFile, mkdir, mkdtemp, open, readdir, readFile, realpath, rename, rm, stat } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { basename, dirname, isAbsolute, join, relative } from 'node:path';
import { pathToFileURL } from 'node:url';
import type {
  LongAgent,
  LongAgentInput,
  ModelProfile,
  Project,
  ProjectInput,
  Result,
  ShellState,
  TaskBase,
  Task,
  TaskInput,
  ToolCatalog,
  ToolRules,
  Lesson,
  LessonAbout,
  NewProfileInput,
  CopyProfileInput,
  Artifact,
  GithubRepo,
  GithubStatus,
  HarnessCatalog,
  ImportResult,
  ProfileUpdate,
  Pipeline,
  PipelineInput,
  PipelineSaved,
  PipelineStagePatch,
  Post,
  SubmissionAnswer,
  TaskFeed,
} from '../../shared/shell';
import { HARNESS_EFFORTS, HARNESSES, LABEL } from '../../shared/shell';
import { submissionOptionKind } from '../../shared/submission';
import { SLUG_PATTERN, slugify } from '../../shared/slug';
import type { Ask, DaemonEvent, Session, Waiting } from '../../shared/types';
import { DaemonError, DaemonUnavailable, noSuchRoute, type DaemonClient } from '../daemon/client';
import { RunError, type Runner } from './exec';
import { Github } from './github';
import { KeyedQueue } from './lock';
import { copyProfileName, importProfileName, newProfileName, PROFILE_NAME_RE, uniqueProfileName } from './profiles';
import { starterPipelines, validatePipeline } from './pipelines';
import { expandHome, fail, MAX_SLUG, validateProject } from './projects';
import {
  addedWorkersMessage,
  agentText,
  allowedRepos,
  orchestratorText,
  RESUMED_AGENT,
  resumedOrchestrator,
  stageText,
  triageLessonsBrief as triageBrief,
  workerText,
  type WorkerFile,
} from './startText';
import type { ShellStore } from './store';
import { Attachments, type FileDeps } from './attachments';
import { artifactKind } from '../../shared/artifacts';
import { attachmentName, splitAttachments, type AttachmentInfo, type PasteResult } from '../../shared/attachments';

export interface ShellDeps {
  home: string;
  store: ShellStore;
  client: DaemonClient;
  git: Runner;
  hopp: Runner;
  pickFolder: () => Promise<string | null>;
  now?: () => number;
  // The user's gh CLI; absent means gh is not set up for this app.
  gh?: Runner;
  // Bound of the fetch before a task on a managed clone (default 60 s).
  fetchTimeoutMs?: number;
  // The dialog, clipboard and previews for attachments; absent outside
  // the app (the CLI's socket never offers them).
  files?: FileDeps;
  // Where a pasted image is saved (default <home>/attachments; the app
  // passes <app home>/attachments).
  attachmentsDir?: string;
  // Opens a URL in the system browser (the app passes Electron's
  // shell.openExternal); absent outside the app.
  openExternal?: (url: string) => Promise<void>;
}

const LIVE = new Set(['spawning', 'running']);

// What hopp and its tools put into a worktree themselves: a worktree changed
// only by these holds no work of the task.
const OWN_FILES = ['AGENTS.md', '.hopp-launch.sh', '.hopp/', '.hopp-refs/', '.playwright-mcp/'];
// Removing a worktree with its dependencies takes longer than a usual git call.
const RELEASE_TIMEOUT_MS = 10 * 60_000;
const FEED_EVENTS = new Set(['post.added', 'ask.created', 'ask.answered', 'ask.withdrawn', 'artifact.published']);
const TEXT_MAX = 2 * 1024 * 1024;

// looksText: a text MIME type, or no NUL byte in the first 8 KB.
function looksText(mime: string, buf: Buffer): boolean {
  if (/^text\/|json|xml|javascript|svg|yaml|markdown/.test(mime)) return true;
  return !buf.subarray(0, 8192).includes(0);
}
export const MAX_ID = 40;
// How many managed clones a launch fetches at once.
const FETCHES_AT_ONCE = 6;
// The queue key of id choices; clone paths are absolute, so it is never one.
const CLAIM = 'claim';

// eachLimited runs fn over items, at most n at a time.
async function eachLimited<T>(items: T[], n: number, fn: (item: T) => Promise<void>): Promise<void> {
  let next = 0;
  const lane = async () => {
    while (next < items.length) await fn(items[next++]!);
  };
  await Promise.all(Array.from({ length: Math.min(n, items.length) }, lane));
}
export const TITLE_MAX = 60;

const ok = <T>(value: T): Result<T> => ({ ok: true, value });

// errorResult turns anything thrown into a Result the page can show.
export function errorResult<T>(err: unknown): Result<T> {
  if (err instanceof DaemonUnavailable) return fail('daemon_unavailable', 'The hopp daemon is not running. Start it and try again.');
  if (err instanceof DaemonError) return fail(err.code, err.message);
  if (err instanceof RunError) return fail('command_failed', err.message);
  return fail('internal_error', err instanceof Error ? err.message : String(err));
}

async function guard<T>(fn: () => Promise<Result<T>>): Promise<Result<T>> {
  try {
    return await fn();
  } catch (err) {
    return errorResult<T>(err);
  }
}

async function isDir(p: string): Promise<boolean> {
  try {
    return (await stat(p)).isDirectory();
  } catch {
    return false;
  }
}

async function writeAtomic(path: string, text: string): Promise<void> {
  const tmp = `${path}.${process.pid}.${Date.now()}.tmp`;
  const f = await open(tmp, 'w', 0o644);
  try {
    await f.writeFile(text);
    await f.sync();
  } finally {
    await f.close();
  }
  try {
    await rename(tmp, path);
  } catch (err) {
    await rm(tmp, { force: true });
    throw err;
  }
}

// taskTitle: the given title, else the brief's first line, cut to 60
// characters at a word boundary with an ellipsis when it is longer.
export function taskTitle(input: Pick<TaskInput, 'title' | 'brief'>): string {
  const t = (input.title ?? '').trim();
  if (t) return t.split('\n')[0]!.slice(0, 200);
  // A brief that is only attachments is named after the first of them.
  const { text, items } = splitAttachments((input.brief ?? '').trim());
  const firstLine = text ? text.split('\n')[0]!.trim() : items.length ? attachmentName(items[0]!.path) : '';
  const first = [...firstLine];
  if (first.length <= TITLE_MAX) return first.join('');
  // Room for the ellipsis; back up to the last space if there is one.
  const head = first.slice(0, TITLE_MAX - 1).join('');
  const space = head.lastIndexOf(' ');
  const cut = space > 0 ? head.slice(0, space) : head;
  return cut.replace(/[\s,;:.\-–—]+$/u, '') + '…';
}

// uniqueId returns base, or base-2, base-3, … : the first that taken()
// refuses, each at most MAX_ID characters.
export async function uniqueId(base: string, taken: (id: string) => Promise<boolean> | boolean): Promise<string> {
  const cut = (s: string, n: number) => s.slice(0, n).replace(/-+$/, '');
  let id = cut(base, MAX_ID);
  for (let n = 2; await taken(id); n++) {
    const suffix = '-' + n;
    id = cut(base, MAX_ID - suffix.length) + suffix;
  }
  return id;
}

export class ShellService {
  private readonly now: () => number;

  private readonly github: Github;
  private readonly profileListeners = new Set<() => void>();
  private readonly attachments: Attachments;

  constructor(private readonly d: ShellDeps) {
    this.now = d.now ?? (() => Math.floor(Date.now() / 1000));
    this.attachments = new Attachments(d.files, d.attachmentsDir ?? join(d.home, 'attachments'));
    const noGh: Runner = async () => {
      throw Object.assign(new RunError('program not found on PATH'), { code: 'ENOENT' });
    };
    this.github = new Github(d.home, d.gh ?? noGh, d.git, undefined, d.fetchTimeoutMs);
  }

  get home(): string {
    return this.d.home;
  }

  state(): Promise<ShellState> {
    return this.d.store.read();
  }

  onChanged(cb: (s: ShellState) => void): () => void {
    return this.d.store.onChanged(cb);
  }

  pickFolder(): Promise<string | null> {
    return this.d.pickFolder();
  }

  // ---- attachments ----------------------------------------------------------

  // The open dialog for attachments: files and folders, several at once.
  pickAttachments(): Promise<AttachmentInfo[]> {
    return this.attachments.pick();
  }

  // What a paste attaches: copied files and folders, or a pasted image saved
  // under <app home>/attachments.
  pasteAttachments(): Promise<PasteResult> {
    return this.attachments.paste();
  }

  // Each path as it is now: a folder or a file, missing or not.
  describePaths(paths: string[]): Promise<AttachmentInfo[]> {
    return this.attachments.describe(paths);
  }

  // Opens an attached path (reveal: shows it in Finder); '' or a message.
  openAttachment(path: string, reveal: boolean): Promise<string> {
    return this.attachments.open(path, reveal);
  }

  // ---- projects -----------------------------------------------------------

  createProject(input: ProjectInput): Promise<Result<Project>> {
    return guard(() =>
      this.d.store.update(async (st) => {
        const r = await validateProject(input, st.projects, this.d.git, this.now());
        if (r.ok) st.projects.push(r.value);
        else throw new Refused(r);
        return r;
      }).catch(refusedResult<Project>),
    );
  }

  updateProject(slug: string, input: ProjectInput): Promise<Result<Project>> {
    return guard(() =>
      this.d.store.update(async (st) => {
        const i = st.projects.findIndex((p) => p.slug === slug);
        if (i < 0) throw new Refused(fail('project_not_found', `No project "${slug}"`));
        const hasTasks = st.tasks.some((t) => t.projectSlug === slug);
        const r = await validateProject(input, st.projects, this.d.git, this.now(), { project: st.projects[i]!, hasTasks });
        if (!r.ok) throw new Refused(r);
        st.projects[i] = r.value;
        return r;
      }).catch(refusedResult<Project>),
    );
  }

  removeProject(slug: string): Promise<Result<null>> {
    return guard(() =>
      this.d.store.update((st) => {
        if (!st.projects.some((p) => p.slug === slug)) throw new Refused(fail('project_not_found', `No project "${slug}"`));
        const n = st.tasks.filter((t) => t.projectSlug === slug && !t.hidden).length;
        if (n > 0) throw new Refused(fail('project_has_tasks', `The project still has ${n} task${n === 1 ? '' : 's'} in the list; remove them from the list first`));
        st.projects = st.projects.filter((p) => p.slug !== slug);
        return ok(null);
      }).catch(refusedResult<null>),
    );
  }

  // ---- profiles -----------------------------------------------------------

  async listProfiles(): Promise<ModelProfile[]> {
    const { profiles, default: def } = await this.d.client.listModelProfiles();
    const all = profiles.map((p) => ({ ...p, isDefault: p.name === def }));
    return [...all.filter((p) => p.enabled), ...all.filter((p) => !p.enabled)];
  }

  // ---- tasks --------------------------------------------------------------

  // Launches run side by side. What must not overlap waits in a queue: the
  // choice of an id (the CLAIM key), and git writes in one clone (its path:
  // a fetch, a worktree add and their undo), so the slow git work of one
  // task never holds a read or a task in another repository.
  private queues = new KeyedQueue();
  private releases: Promise<void> = Promise.resolve();

  // say, when given, hears a line on each slow step of the launch.
  createTask(input: TaskInput, say?: (line: string) => void): Promise<Result<Task>> {
    const tell = (line: string) => {
      try {
        say?.(line);
      } catch {
        // A listener's failure is not the launch's.
      }
    };
    return guard(() => this.launchTask(input, tell));
  }

  private async launchTask(input: TaskInput, say: (line: string) => void): Promise<Result<Task>> {
    const st = await this.d.store.read();
    const project = st.projects.find((p) => p.slug === input.projectSlug);
    if (!project) return fail('project_not_found', 'Choose a project', 'projectSlug');
    const brief = (input.brief ?? '').trim();
    if (!brief) return fail('brief_required', 'Say what needs to be done', 'brief');
    const startedBy = (input.startedBy ?? '').trim() || null;
    if (startedBy) {
      const starter = await this.sessionOrNull(startedBy);
      if (!starter) return fail('starter_unknown', `The daemon has no session "${startedBy}" (the starting agent, from $HOPP_SESSION_ID)`);
      const role = starter.labels?.[LABEL.role];
      if (role === 'orchestrator' || role === 'worker') {
        return fail('starter_not_allowed', `${startedBy} is ${role === 'orchestrator' ? 'an orchestrator' : 'a worker'} of a task, and tasks are not started from inside tasks. Ask your orchestrator or the human instead.`);
      }
    }

    const profiles = await this.listProfiles();
    const enabled = new Map(profiles.filter((p) => p.enabled).map((p) => [p.name, p]));
    const orch = enabled.get(input.orchestratorProfile);
    if (!orch) return fail('profile_unknown', `Choose an enabled profile for the orchestrator`, 'orchestratorProfile');
    const workerNames = input.workerProfiles && input.workerProfiles.length > 0 ? [...new Set(input.workerProfiles)] : [orch.name];
    const workers: ModelProfile[] = [];
    for (const n of workerNames) {
      const p = enabled.get(n);
      if (!p) return fail('profile_unknown', `"${n}" is not an enabled profile`, 'workerProfiles');
      workers.push(p);
    }
    // The profile for checks is one of the workers, so it gets a start text.
    const checkName = (input.checkProfile ?? '').trim() || null;
    if (checkName) {
      const p = enabled.get(checkName);
      if (!p) return fail('profile_unknown', `"${checkName}" is not an enabled profile`, 'checkProfile');
      if (!workers.some((w) => w.name === checkName)) workers.push(p);
    }

    let pipeline: Pipeline | null = null;
    if (input.pipelineId) {
      pipeline = st.pipelines.find((p) => p.id === input.pipelineId) ?? null;
      if (!pipeline) return fail('pipeline_not_found', 'Choose a pipeline, or No pipeline', 'pipelineId');
      pipeline = structuredClone(pipeline);
    }

    const title = taskTitle({ title: input.title, brief });
    let base: string;
    const sessionName = (input.sessionName ?? '').trim();
    if (sessionName) {
      if (!SLUG_PATTERN.test(sessionName) || sessionName.length > MAX_ID) {
        return fail('session_name_invalid', `The session name must start with a letter and use only a-z, 0-9 and dashes, at most ${MAX_ID} characters`, 'sessionName');
      }
      base = sessionName;
    } else {
      base = slugify(title, MAX_ID) || 'task';
    }

    const worktreesDir = join(this.d.home, 'worktrees', project.slug);
    const workDir = (id: string) => (project.orchestratorRepo ? join(worktreesDir, id) : join(this.d.home, 'work', project.slug, id));
    const sessions = await this.d.client.listSessions({ all: true });
    const mailboxes = await this.d.client.listMailboxes();
    const used = new Set<string>([
      ...sessions.map((s) => s.id),
      ...st.tasks.map((t) => t.sessionId),
      ...st.agents.map((a) => a.name),
      ...mailboxes.map((b) => b.name),
    ]);
    const isTaken = async (c: string) => {
      if (used.has(c) || existsSync(workDir(c)) || existsSync(join(this.d.home, 'shell', 'tasks', c))) return true;
      if (project.orchestratorRepo) return this.branchExists(project.orchestratorRepo, 'hopp/' + c);
      return false;
    };

    // Tools sections, one per harness, before anything is written.
    const harnesses = [...new Set([orch.agent, ...workers.map((w) => w.agent)])];
    const toolsPrompt = new Map<string, string>();
    for (const h of harnesses) toolsPrompt.set(h, await this.toolsPromptFor(h));

    // Managed clones: fetched first, so the task and its workers start from
    // the remote's default branch; a plain folder starts from its HEAD.
    // Several clones are fetched at once.
    let worktreeBase = 'HEAD';
    let orchFetch: { fetched: boolean; warning: string } = { fetched: false, warning: '' };
    const repoBases: Record<string, string> = {};
    const managed = allowedRepos(project).filter((r) => this.github.isManaged(r));
    let orchError = '';
    const fetchStart = Date.now();
    if (managed.length) say(`fetching ${managed.length === 1 ? 'the clone' : `${managed.length} clones`} of the project from GitHub…`);
    await eachLimited(managed, FETCHES_AT_ONCE, async (repo) => {
      try {
        const prep = await this.github.prepare(repo, this.queues);
        if (prep.warning) console.warn('hopp: ' + prep.warning);
        repoBases[repo] = prep.base;
        if (repo === project.orchestratorRepo) orchFetch = { fetched: prep.fetched, warning: prep.warning };
      } catch (err) {
        if (repo === project.orchestratorRepo) orchError = (err as Error).message;
        else console.warn('hopp: ' + (err as Error).message);
      }
    });
    if (managed.length) say(`fetched in ${Math.round((Date.now() - fetchStart) / 1000)} s`);
    if (orchError) return fail('repo_empty', orchError);
    if (project.orchestratorRepo && repoBases[project.orchestratorRepo]) worktreeBase = repoBases[project.orchestratorRepo]!;

    // The id is taken by making its texts folder: mkdir is atomic, so of two
    // launches (in two processes) picking the same id only one gets it; in
    // this process the choices take turns, so they do not race at all.
    const tasksDir = join(this.d.home, 'shell', 'tasks');
    const id = await this.queues.run(CLAIM, async () => {
      await mkdir(tasksDir, { recursive: true });
      let c = await uniqueId(base, isTaken);
      for (let tries = 0; ; tries++) {
        try {
          await mkdir(join(tasksDir, c));
          return c;
        } catch (err) {
          if ((err as NodeJS.ErrnoException).code !== 'EEXIST' || tries >= 20) throw err;
          used.add(c);
          c = await uniqueId(base, isTaken);
        }
      }
    });
    const dir = workDir(id);
    const textsDir = this.textsDir(id);
    const made = { worktree: false, folder: false, texts: true };
    let taskBase: TaskBase | null = null;
    let spawnSent = false;
    try {
      await mkdir(worktreesDir, { recursive: true });
      if (project.orchestratorRepo) {
        const repo = project.orchestratorRepo;
        say(`making the worktree ${dir} from ${worktreeBase}…`);
        await this.queues.run(repo, async () => {
          try {
            await this.d.git(['-C', repo, 'worktree', 'add', '-b', 'hopp/' + id, dir, worktreeBase]);
          } catch (err) {
            // git may have made the branch before the checkout failed; the
            // branch is new (uniqueId saw none), so it is this launch's.
            if (await this.branchExists(repo, 'hopp/' + id)) {
              await this.d.git(['-C', repo, 'branch', '-D', 'hopp/' + id]).catch((e) =>
                console.warn(`hopp: could not delete branch hopp/${id} in ${repo}: ${(e as Error).message}`),
              );
            }
            throw err;
          }
        });
        made.worktree = true;
        taskBase = await this.baseOf(dir, project.orchestratorRepo, repoBases[project.orchestratorRepo] ?? null, orchFetch);
      } else {
        await mkdir(join(this.d.home, 'work', project.slug), { recursive: true });
        await mkdir(dir);
        made.folder = true;
      }

      const workerFiles: WorkerFile[] = [];
      for (const w of workers) {
        const file = join(textsDir, `worker-${w.agent}.md`);
        if (!workerFiles.some((f) => f.file === file)) {
          await writeAtomic(file, workerText({ project, taskId: id, title, toolsPrompt: toolsPrompt.get(w.agent) ?? '' }));
        }
        workerFiles.push({ profile: w.name, harness: w.agent, file, description: w.description });
      }
      // Each stage's text is also a file, for the orchestrator to give workers.
      const stageFiles: Record<string, string> = {};
      for (const st of pipeline?.stages ?? []) {
        const file = this.stageFile(id, st.id);
        await writeAtomic(file, stageText(pipeline!, st));
        stageFiles[st.id] = file;
      }
      const systemPrompt = orchestratorText({
        project, taskId: id, title, taskDir: dir, worktreesDir, workers: workerFiles,
        toolsPrompt: toolsPrompt.get(orch.agent) ?? '', extraSystemPrompt: input.extraSystemPrompt, pipeline, brief,
        repoBases, base: taskBase, startedBy, stageFiles, checkProfile: checkName,
      });
      await writeAtomic(join(textsDir, 'orchestrator.md'), systemPrompt);

      const spawnDirs = [...new Set([...allowedRepos(project), worktreesDir, dir])];
      const labels: Record<string, string> = { [LABEL.project]: project.slug, [LABEL.task]: id, [LABEL.role]: 'orchestrator' };
      if (startedBy) labels[LABEL.startedBy] = startedBy;
      say(`starting the orchestrator ${id}…`);
      spawnSent = true;
      await this.d.client.createSession({
        dir, id, profile: orch.name,
        labels,
        spawn_dirs: spawnDirs, system_prompt: systemPrompt, message: brief,
        ...(startedBy ? { watcher: startedBy } : {}),
      });
    } catch (err) {
      // A spawn that may have happened is never undone under a live session.
      const outcome = spawnSent ? await this.spawnOutcome(err, id) : 'refused';
      if (outcome === 'running') {
        // The daemon launched it but its answer was lost: keep and record.
      } else if (outcome === 'unknown') {
        return fail(
          'launch_uncertain',
          `The daemon did not confirm the launch of ${id}. Its worktree is kept in ${dir}; check \`hopp ls\`, and remove the folder by hand if no session ${id} runs.`,
        );
      } else {
        await this.undoLaunch(project, id, dir, textsDir, made);
        return errorResult(err);
      }
    }

    const task: Task = {
      id, projectSlug: project.slug, title, brief, sessionId: id, dir,
      branch: project.orchestratorRepo ? 'hopp/' + id : null,
      orchestratorProfile: orch.name, workerProfiles: workers.map((w) => w.name), addedWorkerProfiles: [], checkProfile: checkName, pipeline, base: taskBase, startedBy,
      status: 'active', hidden: false, createdAt: this.now(), finishedAt: 0,
    };
    const record = () =>
      this.d.store.update((s) => {
        if (!s.tasks.some((t) => t.id === task.id)) s.tasks.push(task);
      });
    try {
      await record().catch(() => record());
    } catch (err) {
      return fail(
        'task_not_recorded',
        `The orchestrator ${id} is running in ${dir}, but the app could not record the task: ${(err as Error).message}. Do not launch it again; stop it with \`hopp kill ${id}\` if it is not wanted.`,
      );
    }
    return ok(task);
  }

  // baseOf reads the commit a new worktree stands on. managedRef is the
  // origin/<branch> it was made from, or null for a folder (then the ref is
  // HEAD and its branch).
  private async baseOf(dir: string, repo: string, managedRef: string | null, f: { fetched: boolean; warning: string }): Promise<TaskBase | null> {
    try {
      const [commit, ts] = (await this.d.git(['-C', dir, 'log', '-1', '--format=%H %ct'])).stdout.trim().split(' ');
      let ref = managedRef ?? 'HEAD';
      if (!managedRef) {
        const branch = (await this.d.git(['-C', repo, 'rev-parse', '--abbrev-ref', 'HEAD']).catch(() => ({ stdout: '' }))).stdout.trim();
        if (branch && branch !== 'HEAD') ref = `HEAD (${branch})`;
      }
      return { ref, commit: commit ?? '', committedAt: Number(ts) || 0, fetched: managedRef ? f.fetched : false, warning: managedRef ? f.warning : '' };
    } catch {
      return null;
    }
  }

  // spawnOutcome decides, after a failed launch request, whether the session
  // exists: "refused" when the daemon said no or never got the request,
  // "running" when it exists anyway, "unknown" when the daemon cannot tell.
  private async spawnOutcome(err: unknown, id: string): Promise<'refused' | 'running' | 'unknown'> {
    if (err instanceof DaemonError && err.status >= 400 && err.status < 500) return 'refused';
    if (err instanceof DaemonUnavailable && err.neverSent) return 'refused';
    try {
      await this.d.client.getSession(id);
      return 'running';
    } catch (e) {
      if (e instanceof DaemonError && e.status === 404) return 'refused';
      return 'unknown';
    }
  }

  // undoLaunch removes exactly what a failed launch made, and nothing else.
  private async undoLaunch(
    project: Project,
    id: string,
    dir: string,
    textsDir: string,
    made: { worktree: boolean; folder: boolean; texts: boolean },
  ): Promise<void> {
    // Best effort: the error that caused the undo is the one to report, but
    // anything left behind is logged so it can be found.
    const quiet = async (what: string, f: () => Promise<unknown>) => {
      try {
        await f();
      } catch (err) {
        console.warn(`hopp: undoing the launch of ${id}, could not ${what}: ${(err as Error).message}`);
      }
    };
    if (made.worktree && project.orchestratorRepo) {
      const repo = project.orchestratorRepo;
      await this.queues.run(repo, async () => {
        await quiet(`remove the worktree ${dir}`, () => this.d.git(['-C', repo, 'worktree', 'remove', '--force', dir]));
        await quiet(`delete the branch hopp/${id}`, () => this.d.git(['-C', repo, 'branch', '-D', 'hopp/' + id]));
      });
    }
    if (made.folder) await quiet(`remove the folder ${dir}`, () => rm(dir, { recursive: true, force: true }));
    if (made.texts) await quiet(`remove ${textsDir}`, () => rm(textsDir, { recursive: true, force: true }));
  }

  private async branchExists(repo: string, branch: string): Promise<boolean> {
    try {
      await this.d.git(['-C', repo, 'rev-parse', '--verify', '--quiet', 'refs/heads/' + branch]);
      return true;
    } catch {
      return false;
    }
  }

  private async toolsPromptFor(harness: string): Promise<string> {
    try {
      return (await this.d.hopp(['tools', 'prompt', '--harness', harness])).stdout;
    } catch (err) {
      throw new RunError('Could not read the tool catalog (hopp tools prompt): ' + (err as Error).message);
    }
  }

  private async findTask(id: string): Promise<Task | null> {
    return (await this.d.store.read()).tasks.find((t) => t.id === id) ?? null;
  }

  private async sessionOrNull(id: string): Promise<Session | null> {
    try {
      return await this.d.client.getSession(id);
    } catch (err) {
      if (err instanceof DaemonError && err.status === 404) return null;
      throw err;
    }
  }

  stopTask(id: string): Promise<Result<null>> {
    return guard(async () => {
      const t = await this.findTask(id);
      if (!t) return fail('task_not_found', `No task "${id}"`);
      const s = await this.sessionOrNull(t.sessionId);
      if (!s) return fail('session_missing', `The task's session ${t.sessionId} is gone from the daemon`);
      await this.d.client.killSession(t.sessionId);
      return ok(null);
    });
  }

  resumeTask(id: string): Promise<Result<null>> {
    return guard(async () => {
      const t = await this.findTask(id);
      if (!t) return fail('task_not_found', `No task "${id}"`);
      if (t.status === 'finished') return fail('task_finished', 'A finished task cannot be resumed');
      const s = await this.sessionOrNull(t.sessionId);
      if (!s) return fail('session_missing', `The task's session ${t.sessionId} is gone from the daemon`);
      if (LIVE.has(s.state)) return ok(null);
      await this.d.client.restoreSession(t.sessionId);
      // The restored start text lists only the launch's profiles: repeat the
      // ones added since. A profile no longer enabled is left out.
      const enabled = new Map((await this.listProfiles()).filter((p) => p.enabled).map((p) => [p.name, p]));
      const added: WorkerFile[] = [];
      for (const n of t.addedWorkerProfiles) {
        const p = enabled.get(n);
        if (p) added.push({ profile: n, harness: p.agent, file: this.workerFile(id, p.agent), description: p.description });
      }
      return this.tellRestarted(t.sessionId, resumedOrchestrator(added));
    });
  }

  // textsDir: the folder of a task's start texts.
  private textsDir(id: string): string {
    return join(this.d.home, 'shell', 'tasks', id);
  }

  private workerFile(id: string, harness: string): string {
    return join(this.textsDir(id), `worker-${harness}.md`);
  }

  // stageFile: the text of one pipeline stage, for workers. A stage id is a
  // slug (validatePipeline), so it is safe in a file name.
  private stageFile(id: string, stageId: string): string {
    return join(this.textsDir(id), `stage-${stageId}.md`);
  }

  // addTaskWorkers adds enabled worker profiles to an active task. Profiles
  // already on the task are skipped; a harness without a start-text file gets
  // one; a running orchestrator is told, a stopped one hears of them on Resume.
  addTaskWorkers(id: string, profiles: string[]): Promise<Result<Task>> {
    return guard(async () => {
      const t = await this.findTask(id);
      if (!t) return fail('task_not_found', `No task "${id}"`);
      if (t.status === 'finished') return fail('task_finished', 'A finished task takes no new workers');
      if (profiles.length === 0) return fail('workers_empty', 'Choose at least one worker profile', 'workerProfiles');
      const enabled = new Map((await this.listProfiles()).filter((p) => p.enabled).map((p) => [p.name, p]));
      for (const n of profiles) {
        if (!enabled.has(n)) return fail('profile_unknown', `"${n}" is not an enabled profile`, 'workerProfiles');
      }
      const fresh = [...new Set(profiles)].filter((n) => !t.workerProfiles.includes(n));
      if (fresh.length === 0) return ok(t);
      const project = (await this.d.store.read()).projects.find((p) => p.slug === t.projectSlug);
      if (!project) return fail('project_not_found', `The task's project "${t.projectSlug}" is gone`);

      // Start texts first, so a profile is never on the task without its file.
      await mkdir(this.textsDir(id), { recursive: true });
      const files: WorkerFile[] = [];
      for (const n of fresh) {
        const harness = enabled.get(n)!.agent;
        const file = this.workerFile(id, harness);
        if (!existsSync(file)) {
          await writeAtomic(file, workerText({ project, taskId: id, title: t.title, toolsPrompt: await this.toolsPromptFor(harness) }));
        }
        files.push({ profile: n, harness, file, description: enabled.get(n)!.description });
      }

      const updated = await this.d.store.update((st) => {
        const x = st.tasks.find((k) => k.id === id);
        if (!x) return null;
        for (const n of fresh) {
          if (!x.workerProfiles.includes(n)) x.workerProfiles.push(n);
          if (!x.addedWorkerProfiles.includes(n)) x.addedWorkerProfiles.push(n);
        }
        return structuredClone(x);
      });
      if (!updated) return fail('task_not_found', `No task "${id}"`);

      // A session gone from the daemon is not live: Resume reports that. Past
      // the store update, any failure says the profiles are saved.
      try {
        const s = await this.sessionOrNull(t.sessionId);
        if (s && LIVE.has(s.state)) await this.d.client.sendMessage({ to: t.sessionId, body: addedWorkersMessage(files) });
      } catch (err) {
        return fail(
          'workers_message',
          `${fresh.join(', ')} saved for ${id}, but telling the orchestrator failed: ${err instanceof Error ? err.message : String(err)}. Write to it in its terminal.`,
        );
      }
      return ok(updated);
    });
  }

  // tellRestarted: a restore relaunches the agent with its start text but no
  // first message and no conversation, so it would sit at an empty prompt.
  private async tellRestarted(session: string, body: string): Promise<Result<null>> {
    try {
      await this.d.client.sendMessage({ to: session, body });
    } catch (err) {
      return fail('resume_message', `${session} restarted, but telling it to continue failed: ${err instanceof Error ? err.message : String(err)}. Write to it in its terminal.`);
    }
    return ok(null);
  }

  finishTask(id: string): Promise<Result<null>> {
    return guard(async () => {
      const t = await this.findTask(id);
      if (!t) return fail('task_not_found', `No task "${id}"`);
      const s = await this.sessionOrNull(t.sessionId);
      if (s && LIVE.has(s.state)) await this.d.client.killSession(t.sessionId, 'done');
      await this.d.store.update((st) => {
        const x = st.tasks.find((k) => k.id === id);
        if (x && x.status !== 'finished') {
          x.status = 'finished';
          x.finishedAt = this.now();
        }
      });
      // The disk is given back after the answer: it can take minutes.
      const run = () => this.releaseWorktrees(t.projectSlug, id).catch((err) => console.warn(`hopp: finishing ${id}, could not release its worktrees: ${(err as Error).message}`));
      this.releases = this.releases.then(run, run);
      return ok(null);
    });
  }

  // released resolves when the worktrees of every task finished so far have
  // been dealt with.
  released(): Promise<void> {
    return this.releases;
  }

  // releaseWorktrees gives back the disk of a finished task: its own worktree
  // and the worker worktrees named <id>-<name> beside it. A worktree with
  // nothing uncommitted is removed; one with uncommitted work stays and loses
  // only what git ignores (dependencies, build output). Branches are never
  // deleted, so every commit stays in the repository. A folder that is not a
  // worktree, one a live session runs in, and one that belongs to another
  // task whose id starts the same way are left alone.
  private async releaseWorktrees(projectSlug: string, id: string): Promise<void> {
    const base = join(this.d.home, 'worktrees', projectSlug);
    let names: string[];
    try {
      names = await readdir(base);
    } catch {
      return;
    }
    const st = await this.d.store.read();
    const longer = st.tasks.filter((k) => k.projectSlug === projectSlug && k.id.startsWith(id + '-')).map((k) => k.id);
    const of = (n: string, task: string) => n === task || n.startsWith(task + '-');
    const mine = names.filter((n) => of(n, id) && !longer.some((o) => of(n, o)));
    if (!mine.length) return;
    // Without the list of sessions nothing is removed.
    const live = (await this.d.client.listSessions({ all: true })).filter((s) => LIVE.has(s.state)).map((s) => s.dir);
    for (const n of mine) {
      const dir = join(base, n);
      if (live.some((l) => l === dir || l.startsWith(dir + '/'))) continue;
      try {
        await this.releaseWorktree(dir);
      } catch (err) {
        console.warn(`hopp: finishing ${id}, could not release ${dir}: ${(err as Error).message}`);
      }
    }
  }

  private async releaseWorktree(dir: string): Promise<void> {
    if (!existsSync(join(dir, '.git'))) return;
    const status = (await this.d.git(['-C', dir, 'status', '--porcelain'])).stdout.split('\n').filter(Boolean);
    const work = status.filter((l) => {
      const path = l.slice(3).replace(/^"|"$/g, '');
      return !OWN_FILES.some((o) => path === o || path.startsWith(o));
    });
    if (work.length) {
      await this.d.git(['-C', dir, 'clean', '-fdXq'], { timeoutMs: RELEASE_TIMEOUT_MS });
      return;
    }
    const common = (await this.d.git(['-C', dir, 'rev-parse', '--path-format=absolute', '--git-common-dir'])).stdout.trim();
    const repo = basename(common) === '.git' ? dirname(common) : common;
    await this.queues.run(repo, () => this.d.git(['--git-dir', common, 'worktree', 'remove', '--force', dir], { timeoutMs: RELEASE_TIMEOUT_MS }));
  }

  hideTask(id: string): Promise<Result<null>> {
    return guard(async () => {
      const t = await this.findTask(id);
      if (!t) return fail('task_not_found', `No task "${id}"`);
      const s = await this.sessionOrNull(t.sessionId);
      if (s && LIVE.has(s.state)) return fail('task_running', 'Stop or finish the task before removing it from the list');
      await this.d.store.update((st) => {
        const x = st.tasks.find((k) => k.id === id);
        if (x) x.hidden = true;
      });
      return ok(null);
    });
  }

  // ---- long-lived agents ----------------------------------------------------

  // checkAgentName: the reasons a name cannot be an agent's, field "name".
  // Besides the store, it asks the daemon whether a launch with this id
  // would be refused (a hopp session of that id in any state, or a live tmux
  // session of that name outside hopp); a daemon that cannot answer leaves
  // that to Start.
  private async checkAgentName(name: string, st: ShellState): Promise<Result<null>> {
    if (!name || !SLUG_PATTERN.test(name) || name.length > MAX_SLUG) {
      return fail('name_invalid', `The name must start with a letter and use only a-z, 0-9 and dashes, at most ${MAX_SLUG} characters`, 'name');
    }
    if (st.agents.some((a) => a.name === name)) return fail('name_taken', `An agent named "${name}" exists`, 'name');
    if (st.tasks.some((t) => t.sessionId === name)) return fail('name_taken', `"${name}" is the session of a task`, 'name');
    const holder = await this.d.client.sessionIdHolder(name);
    if (holder === 'tmux') return fail('name_in_tmux', tmuxTaken(name), 'name');
    if (holder === 'session') {
      return fail('name_taken', `hopp has a session named "${name}" from before. Choose another name, or remove that session with \`hopp rm ${name}\`.`, 'name');
    }
    return ok(null);
  }

  // dropEmptyMailbox removes a mailbox that holds no letters; one with
  // letters stays, since removing it would delete them.
  private async dropEmptyMailbox(name: string): Promise<void> {
    const box = (await this.d.client.listMailboxes()).find((b) => b.name === name);
    if (!box || box.total > 0) return;
    try {
      await this.d.client.removeMailbox(name);
    } catch (err) {
      if (!(err instanceof DaemonError && err.code === 'mailbox_not_found')) throw err;
    }
  }

  private async addAgentMailbox(name: string): Promise<void> {
    try {
      await this.d.client.addMailbox(name);
    } catch (err) {
      if (!(err instanceof DaemonError && err.code === 'mailbox_exists')) throw err;
    }
  }

  // cancelReminders cancels what still waits for name. A daemon without
  // reminders has nothing to cancel.
  private async cancelReminders(name: string): Promise<void> {
    try {
      for (const r of await this.d.client.listReminders(name)) await this.d.client.cancelReminder(r.id);
    } catch (err) {
      if (!noSuchRoute(err)) throw err;
    }
  }

  // moveReminders hands the reminders and watched tasks of a renamed agent to
  // its new name. A daemon without reminders has none to move.
  private async moveReminders(from: string, to: string): Promise<void> {
    try {
      await this.d.client.moveReminders(from, to);
    } catch (err) {
      if (!noSuchRoute(err)) throw err;
    }
  }

  createAgent(input: LongAgentInput): Promise<Result<LongAgent>> {
    return guard(async () => {
      const name = (input.name ?? '').trim();
      const st = await this.d.store.read();
      const bad = await this.checkAgentName(name, st);
      if (!bad.ok) return bad;
      const profiles = await this.listProfiles();
      if (!profiles.some((p) => p.enabled && p.name === input.profile)) return fail('profile_unknown', 'Choose an enabled profile', 'profile');
      const dir = expandHome((input.dir ?? '').trim());
      if (!dir || !isAbsolute(dir) || !(await isDir(dir))) return fail('folder_missing', 'Choose an existing folder', 'dir');
      await this.addAgentMailbox(name);
      const agent: LongAgent = { name, profile: input.profile, dir, createdAt: this.now() };
      return this.d.store.update((s) => {
        if (s.agents.some((a) => a.name === name)) throw new Refused(fail('name_taken', `An agent named "${name}" exists`, 'name'));
        s.agents.push(agent);
        return ok(agent);
      }).catch(refusedResult<LongAgent>);
    });
  }

  startAgent(name: string): Promise<Result<null>> {
    return guard(async () => {
      const a = (await this.d.store.read()).agents.find((x) => x.name === name);
      if (!a) return fail('agent_not_found', `No agent "${name}"`);
      const s = await this.sessionOrNull(name);
      if (s) {
        if (LIVE.has(s.state)) return ok(null);
        if (s.state === 'done') {
          return fail('agent_done', `The session "${name}" ended as done and cannot be restored; remove its record with \`hopp rm ${name}\` to start it fresh`);
        }
        await this.d.client.restoreSession(name);
        return this.tellRestarted(name, RESUMED_AGENT);
      }
      const prof = (await this.listProfiles()).find((p) => p.name === a.profile);
      if (!prof || !prof.enabled) return fail('profile_unknown', `The agent's profile "${a.profile}" is not enabled`);
      try {
        await this.d.client.createSession({
          dir: a.dir, id: name, profile: a.profile, labels: { 'hopp.agent': name },
          system_prompt: agentText({ toolsPrompt: await this.toolsPromptFor(prof.agent) }),
        });
      } catch (err) {
        // hopp has no session of this id (checked above), so the daemon
        // refused it for a live tmux session of that name outside hopp.
        if (err instanceof DaemonError && err.code === 'session_exists') return fail('name_in_tmux', tmuxTaken(name));
        throw err;
      }
      return ok(null);
    });
  }

  stopAgent(name: string): Promise<Result<null>> {
    return guard(async () => {
      const a = (await this.d.store.read()).agents.find((x) => x.name === name);
      if (!a) return fail('agent_not_found', `No agent "${name}"`);
      const s = await this.sessionOrNull(name);
      if (s && LIVE.has(s.state)) await this.d.client.killSession(name);
      return ok(null);
    });
  }

  removeAgent(name: string): Promise<Result<null>> {
    return guard(async () => {
      const a = (await this.d.store.read()).agents.find((x) => x.name === name);
      if (!a) return fail('agent_not_found', `No agent "${name}"`);
      const s = await this.sessionOrNull(name);
      if (s && LIVE.has(s.state)) return fail('agent_running', 'Stop the agent before removing it');
      // Before the store: a failure leaves the agent there to try again.
      await this.cancelReminders(name);
      await this.d.store.update((st) => {
        st.agents = st.agents.filter((x) => x.name !== name);
      });
      await this.dropEmptyMailbox(name);
      return ok(null);
    });
  }

  renameAgent(name: string, newName: string): Promise<Result<LongAgent>> {
    return guard(async () => {
      const st = await this.d.store.read();
      const a = st.agents.find((x) => x.name === name);
      if (!a) return fail('agent_not_found', `No agent "${name}"`);
      const to = (newName ?? '').trim();
      if (to === name) return ok(a);
      const s = await this.sessionOrNull(name);
      if (s && LIVE.has(s.state)) return fail('agent_running', 'Stop the agent before renaming it');
      const bad = await this.checkAgentName(to, st);
      if (!bad.ok) return bad;
      await this.addAgentMailbox(to);
      const r = await this.d.store.update((x) => {
        if (x.agents.some((k) => k.name === to)) throw new Refused(fail('name_taken', `An agent named "${to}" exists`, 'name'));
        const k = x.agents.find((y) => y.name === name);
        if (!k) throw new Refused(fail('agent_not_found', `No agent "${name}"`));
        k.name = to;
        return ok({ ...k });
      }).catch(refusedResult<LongAgent>);
      if (!r.ok) return r;
      try {
        await this.moveReminders(name, to);
      } catch (err) {
        // The old mailbox stays, so what still goes to the old name waits there.
        return fail('reminders_not_moved', `The agent was renamed to ${to}, but its reminders were not moved: ${(err as Error).message}`);
      }
      await this.dropEmptyMailbox(name);
      return r;
    });
  }

  async agentMail(): Promise<Record<string, number>> {
    const st = await this.d.store.read();
    if (st.agents.length === 0) return {};
    const [boxes, sessions] = await Promise.all([this.d.client.listMailboxes(), this.d.client.listSessions()]);
    const live = new Set(sessions.filter((s) => LIVE.has(s.state)).map((s) => s.id));
    const out: Record<string, number> = {};
    for (const a of st.agents) {
      if (live.has(a.name)) continue;
      out[a.name] = boxes.find((b) => b.name === a.name)?.unread ?? 0;
    }
    return out;
  }

  waiting(): Promise<Waiting> {
    return this.d.client.waiting();
  }

  // ---- tools ----------------------------------------------------------------

  async listTools(): Promise<ToolCatalog> {
    const r = await this.d.hopp(['--json', 'tools', 'list', '--all']);
    const parsed = JSON.parse(r.stdout) as Partial<ToolCatalog>;
    return { tools: parsed.tools ?? [], broken: parsed.broken ?? [] };
  }

  async toolUsage(name: string): Promise<string> {
    const r = await this.d.hopp(['--json', 'tools', 'show', name, '--all']);
    return (JSON.parse(r.stdout) as { usage?: string }).usage ?? '';
  }

  setToolEnabled(name: string, enabled: boolean): Promise<Result<null>> {
    return guard(async () => {
      await this.d.hopp(['tools', enabled ? 'enable' : 'disable', name]);
      return ok(null);
    });
  }

  async toolRules(): Promise<ToolRules> {
    const r = await this.d.hopp(['--json', 'tools', 'rules']);
    const p = JSON.parse(r.stdout) as { text?: string; modified_at?: number };
    return { text: p.text ?? '', modifiedAt: p.modified_at ?? 0 };
  }

  setToolRules(text: string): Promise<Result<ToolRules>> {
    return guard(async () => {
      const dir = join(this.d.home, 'tools');
      await mkdir(dir, { recursive: true });
      const body = text.length > 0 && !text.endsWith('\n') ? text + '\n' : text;
      await writeAtomic(join(dir, 'rules.md'), body);
      return ok(await this.toolRules());
    });
  }

  // ---- lessons --------------------------------------------------------------

  listLessons(status: 'new' | 'closed' | 'all'): Promise<Lesson[]> {
    return this.d.client.listLessons(status);
  }

  closeLesson(id: number): Promise<Result<null>> {
    return guard(async () => {
      await this.d.client.closeLesson(id);
      return ok(null);
    });
  }

  // setLessonAbout sorts a lesson: about hopp, about a project, or unsorted.
  setLessonAbout(id: number, about: LessonAbout | null): Promise<Result<null>> {
    return guard(async () => {
      await this.d.client.setLessonLabels(id, { [LABEL.about]: about ?? '' });
      return ok(null);
    });
  }

  // setLessonProject names the project a lesson is about, or none.
  setLessonProject(id: number, slug: string | null): Promise<Result<null>> {
    return guard(async () => {
      if (slug !== null && !(await this.d.store.read()).projects.some((p) => p.slug === slug)) {
        return fail('project_not_found', `No project "${slug}"`);
      }
      await this.d.client.setLessonLabels(id, { [LABEL.project]: slug ?? '' });
      return ok(null);
    });
  }

  // lessonToGuardrails appends the lesson's text to its project's Guardrails
  // as one bullet that names the lesson, and closes the lesson. A lesson
  // already there is not added twice.
  lessonToGuardrails(id: number): Promise<Result<null>> {
    return guard(async () => {
      const lesson = (await this.d.client.listLessons('all')).find((l) => l.id === id);
      if (!lesson) return fail('lesson_not_found', `No lesson #${id}`);
      const slug = lesson.labels?.[LABEL.project] ?? '';
      if (!slug) return fail('lesson_no_project', `Lesson #${id} is not about a project; move it to one first`);
      const mark = `(lesson #${id})`;
      const bullet = '- ' + lesson.body.trim().replace(/\n+/g, '\n  ') + ' ' + mark;
      const r = await this.d.store
        .update((st) => {
          const p = st.projects.find((x) => x.slug === slug);
          if (!p) throw new Refused(fail('project_not_found', `Lesson #${id} is about "${slug}", which is not a project of the app`));
          if (!p.guardrails.includes(mark)) p.guardrails = p.guardrails.trimEnd() ? p.guardrails.trimEnd() + '\n' + bullet : bullet;
          return ok(null);
        })
        .catch(refusedResult<null>);
      if (!r.ok) return r;
      await this.d.client.closeLesson(id);
      return ok(null);
    });
  }

  async triageLessonsBrief(slug: string): Promise<string> {
    return triageBrief(slug);
  }

  // ---- pipelines -------------------------------------------------------------

  // seedPipelines adds the starter pipelines once, to a store that has none.
  async seedPipelines(): Promise<boolean> {
    return this.d.store.seedOnce('starter-pipelines', (st) => {
      if (st.pipelines.length === 0) st.pipelines.push(...starterPipelines(this.now()));
    });
  }

  createPipeline(input: PipelineInput): Promise<Result<Pipeline>> {
    return guard(() =>
      this.d.store.update((st) => {
        const r = validatePipeline(input, st.pipelines, this.now());
        if (!r.ok) throw new Refused(r);
        st.pipelines.push(r.value);
        return r;
      }).catch(refusedResult<Pipeline>),
    );
  }

  // updatePipeline changes a stored pipeline. The version it replaces is
  // first written to <home>/shell/pipeline-history/<id>/<time>.json, in the
  // shape savePipeline takes; when that write fails nothing is stored. An
  // input that is the stored pipeline already stores nothing.
  async updatePipeline(id: string, input: PipelineInput): Promise<Result<Pipeline>> {
    const r = await this.savePipeline(id, input);
    return r.ok ? ok(r.value.pipeline) : r;
  }

  // savePipeline creates a pipeline (id null) or changes one, and says what
  // it replaced and where that version was kept.
  savePipeline(id: string | null, input: PipelineInput): Promise<Result<PipelineSaved>> {
    if (id === null) {
      return guard(async () => {
        const r = await this.createPipeline(input);
        return r.ok ? ok({ pipeline: r.value, previous: null, history: null, changed: true }) : r;
      });
    }
    return guard(() =>
      this.d.store.update(async (st) => {
        const i = st.pipelines.findIndex((p) => p.id === id);
        if (i < 0) throw new Refused(fail('pipeline_not_found', `No pipeline "${id}"`));
        return this.editPipeline(st.pipelines, i, input);
      }).catch(refusedResult<PipelineSaved>),
    );
  }

  // setPipelineStage changes the given fields of one stage (named by its id
  // or its name, in any case) and keeps everything else.
  setPipelineStage(id: string, stage: string, patch: PipelineStagePatch): Promise<Result<PipelineSaved>> {
    return guard(() =>
      this.d.store.update(async (st) => {
        const i = st.pipelines.findIndex((p) => p.id === id);
        if (i < 0) throw new Refused(fail('pipeline_not_found', `No pipeline "${id}"`));
        const p = st.pipelines[i]!;
        const k = stage.trim().toLowerCase();
        const target = p.stages.find((s) => s.id === stage) ?? p.stages.find((s) => s.name.toLowerCase() === k);
        if (!target) {
          const known = p.stages.map((s) => `${s.id} ("${s.name}")`).join(', ');
          throw new Refused(fail('stage_not_found', `no stage "${stage}" in pipeline ${p.id}. Stages: ${known}`));
        }
        const stages = p.stages.map((s) => (s.id === target.id ? { ...s, ...definedOnly(patch) } : { ...s }));
        return this.editPipeline(st.pipelines, i, { name: p.name, stages });
      }).catch(refusedResult<PipelineSaved>),
    );
  }

  // editPipeline replaces pipelines[i] with input, inside a store update.
  // An unchanged pipeline is refused with an ok result, so nothing is written.
  private async editPipeline(pipelines: Pipeline[], i: number, input: PipelineInput): Promise<Result<PipelineSaved>> {
    const old = pipelines[i]!;
    const r = validatePipeline(input, pipelines, this.now(), old);
    if (!r.ok) throw new Refused(r);
    if (samePipeline(old, r.value)) throw new Refused(ok({ pipeline: old, previous: old, history: null, changed: false }));
    // The old version is on disk before the new one is stored.
    let history: string;
    try {
      history = await this.keepPipelineVersion(old);
    } catch (err) {
      throw new Refused(fail('history_failed', `The previous version of "${old.name}" could not be kept, so the pipeline was not changed: ${(err as Error).message}`));
    }
    pipelines[i] = r.value;
    return ok({ pipeline: r.value, previous: old, history, changed: true });
  }

  private async keepPipelineVersion(p: Pipeline): Promise<string> {
    const dir = join(this.d.home, 'shell', 'pipeline-history', p.id);
    await mkdir(dir, { recursive: true });
    // 2026-12-08T10-11-12.345Z: the time, with no colon in a file name.
    const stamp = new Date().toISOString().replace(/:/g, '-');
    let file = join(dir, `${stamp}.json`);
    for (let n = 2; existsSync(file); n++) file = join(dir, `${stamp}-${n}.json`);
    await writeAtomic(file, JSON.stringify(p, null, 2) + '\n');
    return file;
  }

  removePipeline(id: string): Promise<Result<null>> {
    return guard(() =>
      this.d.store.update((st) => {
        if (!st.pipelines.some((p) => p.id === id)) throw new Refused(fail('pipeline_not_found', `No pipeline "${id}"`));
        st.pipelines = st.pipelines.filter((p) => p.id !== id);
        return ok(null);
      }).catch(refusedResult<null>),
    );
  }

  // ---- the feed --------------------------------------------------------------

  async taskFeed(taskId: string): Promise<TaskFeed> {
    const t = await this.findTask(taskId);
    if (!t) throw new Error(`No task "${taskId}"`);
    const labels = { [LABEL.task]: t.id };
    const posts: Post[] = [];
    for (let after = 0; ; ) {
      const page = await this.d.client.listPosts({ labels, after, limit: 500 });
      posts.push(...page);
      if (page.length < 500) break;
      after = page[page.length - 1]!.id;
    }
    // Asks: the daemon does not copy a session's labels into its asks, so an
    // ask belongs to the task when it carries the task's label or comes from
    // one of the task's sessions (the orchestrator, or a session labelled
    // with the task).
    const [allAsks, sessions, stored] = await Promise.all([
      this.d.client.listAsks({ status: 'all' }),
      this.d.client.listSessions({ all: true }),
      this.d.client.listArtifacts({ scope: t.sessionId, versions: true }),
    ]);
    const mine = new Set([t.sessionId, ...sessions.filter((s) => s.labels?.[LABEL.task] === t.id).map((s) => s.id)]);
    const asks = allAsks.filter((a) => a.labels?.[LABEL.task] === t.id || mine.has(a.from));
    const artifacts: Artifact[] = stored.map(({ path: _path, ...a }) => a);
    const byTime = <T extends { id: number; created_at: number }>(a: T, b: T) => a.created_at - b.created_at || a.id - b.id;
    return { posts: posts.sort(byTime), asks: [...asks].sort(byTime), artifacts: artifacts.sort(byTime) };
  }

  postToTask(taskId: string, text: string, stageId?: string): Promise<Result<Post>> {
    return guard(async () => {
      const t = await this.findTask(taskId);
      if (!t) return fail('task_not_found', `No task "${taskId}"`);
      const body = text.trim();
      if (!body) return fail('text_required', 'Write something first', 'text');
      if (stageId && !t.pipeline?.stages.some((s) => s.id === stageId)) return fail('stage_unknown', `The task has no stage "${stageId}"`);
      const s = await this.sessionOrNull(t.sessionId);
      if (!s || !LIVE.has(s.state)) return fail('orchestrator_not_running', 'The orchestrator is not running; resume the task to write to it');
      await this.d.client.sendMessage({ to: t.sessionId, body });
      const labels: Record<string, string> = { [LABEL.project]: t.projectSlug, [LABEL.task]: t.id };
      if (stageId) labels[LABEL.stage] = stageId;
      // The message is what matters: once it is sent, a failure to record the
      // post must not make the human send it again.
      try {
        return ok(await this.d.client.createPost({ from: '', body, labels }));
      } catch (err) {
        console.warn(`hopp: sent to ${t.sessionId} but could not record it in the feed: ${(err as Error).message}`);
        return ok({ id: 0, from: '', labels, body, attachments: [], created_at: this.now() });
      }
    });
  }

  // answerSubmission sends one of the ask's options, exactly as written;
  // the daemon refuses anything that is not one of them. A return option
  // needs the text of what to fix.
  answerSubmission(askId: number, answer: SubmissionAnswer): Promise<Result<Ask>> {
    return guard(async () => {
      const text = (answer.text ?? '').trim();
      if (submissionOptionKind(answer.choice) === 'return' && !text) return fail('text_required', 'Say what should be fixed', 'text');
      return ok(await this.d.client.answerAsk(askId, text ? { choice: answer.choice, answer: text } : { choice: answer.choice }));
    });
  }

  // feedTaskOf names the task a daemon event belongs to, from the labels the
  // event carries (the item's own, then the session's); null when none.
  feedTaskOf(e: DaemonEvent): string | null {
    if (!FEED_EVENTS.has(e.type)) return null;
    const data = e.data ?? {};
    for (const key of ['post_labels', 'ask_labels', 'artifact_labels', 'labels']) {
      const l = data[key] as Record<string, unknown> | undefined;
      const t = l && typeof l[LABEL.task] === 'string' ? (l[LABEL.task] as string) : '';
      if (t) return t;
    }
    return null;
  }

  // feedTaskFor: feedTaskOf, and for an artifact published without the
  // task's label (a task without a pipeline is not told to label them) the
  // task whose orchestrator's session is the artifact's scope.
  async feedTaskFor(e: DaemonEvent): Promise<string | null> {
    const byLabel = this.feedTaskOf(e);
    if (byLabel || e.type !== 'artifact.published') return byLabel;
    const scope = e.data?.['scope'];
    if (typeof scope !== 'string' || !scope) return null;
    return (await this.d.store.read()).tasks.find((t) => t.sessionId === scope)?.id ?? null;
  }

  // ---- artifacts ---------------------------------------------------------------

  // artifactFile returns the stored file of an artifact version, only when it
  // lies inside $HOPP_HOME/artifacts.
  async artifactFile(id: number): Promise<{ path: string; mime: string; size: number; name: string; version: number; filename: string }> {
    const a = await this.d.client.getArtifact(id);
    const root = await realpath(join(this.d.home, 'artifacts'));
    const real = await realpath(a.path);
    const rel = relative(root, real);
    if (!rel || rel.startsWith('..') || isAbsolute(rel)) throw new Error('artifact file is outside the artifacts folder');
    const info = await stat(real);
    if (!info.isFile()) throw new Error('artifact is not a file');
    return { path: real, mime: a.mime || 'application/octet-stream', size: info.size, name: a.name, version: a.version, filename: a.filename };
  }

  // openArtifactInBrowser opens an HTML artifact version's stored file in the
  // system browser, where it is an ordinary local page. Only a file inside
  // $HOPP_HOME/artifacts (artifactFile) of kind html is opened. A browser
  // renders a local file by its extension, so a stored file without .html
  // or .htm is opened as a copy named <name>-v<version>.html in a new
  // folder under the OS temp folder.
  openArtifactInBrowser(id: number): Promise<Result<null>> {
    return guard(async () => {
      const openUrl = this.d.openExternal;
      if (!openUrl) return fail('unavailable', 'Opening a browser is not available here');
      const f = await this.artifactFile(id);
      if (artifactKind({ mime: f.mime, filename: f.filename }) !== 'html') return fail('not_html', 'Only an HTML artifact opens in the browser');
      let path = f.path;
      if (!/\.html?$/i.test(path)) {
        const dir = await mkdtemp(join(tmpdir(), 'hopp-artifact-'));
        path = join(dir, `${f.name.replace(/[^A-Za-z0-9._-]+/g, '-') || 'artifact'}-v${f.version}.html`);
        await copyFile(f.path, path);
      }
      await openUrl(pathToFileURL(path).href);
      return ok(null);
    });
  }

  artifactText(id: number): Promise<Result<string>> {
    return guard(async () => {
      const f = await this.artifactFile(id);
      if (f.size > TEXT_MAX) return fail('too_large', 'The file is larger than 2 MB; open it with a viewer instead');
      const buf = await readFile(f.path);
      if (!looksText(f.mime, buf)) return fail('not_text', 'The file is not text');
      return ok(buf.toString('utf8'));
    });
  }

  // ---- GitHub ------------------------------------------------------------------

  githubStatus(): Promise<GithubStatus> {
    return this.github.status();
  }

  listGithubRepos(query: string): Promise<Result<GithubRepo[]>> {
    return guard(() => this.github.list(query));
  }

  addGithubRepo(fullName: string): Promise<Result<{ path: string }>> {
    return guard(() => this.github.add(fullName));
  }

  // ---- model profiles ----------------------------------------------------------

  onProfilesChanged(cb: () => void): () => void {
    this.profileListeners.add(cb);
    return () => this.profileListeners.delete(cb);
  }

  private profilesChanged(): void {
    for (const cb of this.profileListeners) {
      try {
        cb();
      } catch {
        // a listener's failure is not ours
      }
    }
  }

  // A profile change: run it, tell listeners when it worked.
  private profileOp<T>(fn: () => Promise<Result<T>>): Promise<Result<T>> {
    return guard(async () => {
      const r = await fn();
      if (r.ok) this.profilesChanged();
      return r;
    });
  }

  setProfileEnabled(name: string, enabled: boolean): Promise<Result<ModelProfile>> {
    return this.profileOp(async () => {
      if (!enabled) {
        const { default: def } = await this.d.client.listModelProfiles();
        if (def === name) {
          return fail('profile_is_default', `${name} is the default profile; make another profile the default before switching it off`);
        }
      }
      return ok(await this.d.client.patchModelProfile(name, { enabled }));
    });
  }

  updateProfile(name: string, update: ProfileUpdate): Promise<Result<ModelProfile>> {
    return this.profileOp(async () => {
      const body: Partial<ModelProfile> = {};
      if (update.description !== undefined) body.description = update.description;
      if (update.model !== undefined) body.model = update.model;
      if (update.effort !== undefined) body.effort = update.effort;
      return ok(await this.d.client.patchModelProfile(name, body));
    });
  }

  setDefaultProfile(name: string): Promise<Result<null>> {
    return this.profileOp(async () => {
      await this.d.client.setDefaultProfile(name);
      return ok(null);
    });
  }

  removeProfile(name: string): Promise<Result<null>> {
    return this.profileOp(async () => {
      const sessions = (await this.d.client.listSessions()).filter((s) => s.profile === name && LIVE.has(s.state));
      const tasks = (await this.d.store.read()).tasks.filter(
        (t) => t.status === 'active' && (t.orchestratorProfile === name || t.workerProfiles.includes(name)),
      );
      if (sessions.length || tasks.length) {
        const what = [
          ...sessions.map((s) => `session ${s.id}`),
          ...tasks.map((t) => `task "${t.title}"`),
        ];
        return fail('profile_in_use', `${name} is in use by ${what.slice(0, 5).join(', ')}${what.length > 5 ? ` and ${what.length - 5} more` : ''}; finish or stop them first, or switch the profile off instead`);
      }
      await this.d.client.deleteModelProfile(name);
      return ok(null);
    });
  }

  moveProfile(name: string, position: number): Promise<Result<null>> {
    return this.profileOp(async () => {
      const { profiles } = await this.d.client.listModelProfiles();
      const order = [...profiles].sort((a, b) => a.position - b.position);
      const i = order.findIndex((p) => p.name === name);
      if (i < 0) return fail('profile_not_found', `No profile ${name}`);
      const [p] = order.splice(i, 1);
      order.splice(Math.max(0, Math.min(position, order.length)), 0, p!);
      for (const [k, x] of order.entries()) {
        if (x.position !== k) await this.d.client.patchModelProfile(x.name, { position: k });
      }
      return ok(null);
    });
  }

  modelCatalog(): Promise<Result<HarnessCatalog[]>> {
    return guard(async () => {
      const [raw, { profiles }] = await Promise.all([this.d.client.modelCatalog(), this.d.client.listModelProfiles()]);
      const used = new Set(profiles.map((p) => p.agent + '\u0000' + p.model));
      return ok(
        raw.map((c) => ({
          agent: c.agent, source: c.source ?? '', warning: c.warning ?? '',
          models: (c.models ?? []).map((m) => ({
            id: m.id, name: m.name ?? '', description: m.description ?? '', main: !!m.main, efforts: m.efforts ?? [],
            known: used.has(c.agent + '\u0000' + m.id),
          })),
        })),
      );
    });
  }

  // ---- models-add: a profile the human adds or copies ----

  addProfile(input: NewProfileInput): Promise<Result<ModelProfile>> {
    return this.profileOp(() => this.createProfile(input, null));
  }

  copyProfile(name: string, input: CopyProfileInput): Promise<Result<ModelProfile>> {
    return this.profileOp(async () => {
      const { profiles } = await this.d.client.listModelProfiles();
      const src = profiles.find((p) => p.name === name);
      if (!src) return fail('profile_not_found', `No profile ${name}`);
      const effort = input.effort ?? src.effort;
      return this.createProfile(
        { name: input.name, agent: src.agent, model: src.model, effort, description: input.description ?? src.description },
        src,
      );
    });
  }

  // createProfile checks input field by field, names it when it has no name
  // (the import naming, or the copy's), and creates it, on.
  private async createProfile(input: NewProfileInput, copyOf: ModelProfile | null): Promise<Result<ModelProfile>> {
    const agent = (input.agent ?? '').trim();
    if (!(HARNESSES as readonly string[]).includes(agent)) return fail('agent_unknown', `Choose one of: ${HARNESSES.join(', ')}`, 'agent');
    const model = (input.model ?? '').trim();
    if (!model) return fail('model_required', 'Name the model: one from the list or the id the harness takes', 'model');
    if (/\s/.test(model)) return fail('model_invalid', 'A model id has no spaces', 'model');
    const effort = (input.effort ?? '').trim();
    if (effort) {
      const listed = (await this.d.client.modelCatalog()).find((c) => c.agent === agent)?.models?.find((m) => m.id === model);
      const levels = listed ? (listed.efforts ?? []) : (HARNESS_EFFORTS[agent] ?? []);
      if (levels.length === 0) return fail('bad_effort', `${model} has no effort setting; leave it at default`, 'effort');
      if (!levels.includes(effort)) return fail('bad_effort', `Effort ${effort} is not one of ${listed ? model : agent}'s: ${levels.join(', ')}`, 'effort');
    }
    const { profiles } = await this.d.client.listModelProfiles();
    const taken = new Set(profiles.map((p) => p.name));
    let name = (input.name ?? '').trim();
    if (name) {
      if (!PROFILE_NAME_RE.test(name)) return fail('name_invalid', 'Use a-z, 0-9 and dashes, starting with a letter or digit, at most 40 characters', 'name');
      if (taken.has(name)) return fail('name_taken', `A profile named ${name} exists`, 'name');
    } else {
      name = copyOf ? copyProfileName(copyOf, effort, taken) : newProfileName(agent, model, effort, taken);
    }
    try {
      return ok(
        await this.d.client.createModelProfile({ name, agent, model, effort, description: (input.description ?? '').trim(), enabled: input.enabled ?? true }),
      );
    } catch (err) {
      if (err instanceof DaemonError) {
        const field = { profile_exists: 'name', bad_effort: 'effort', agent_unavailable: 'agent' }[err.code];
        if (field) return fail(err.code === 'profile_exists' ? 'name_taken' : err.code, err.message, field);
      }
      throw err;
    }
  }

  // Imports run one at a time: two at once would pick the same names.
  private imports: Promise<unknown> = Promise.resolve();

  importModels(): Promise<Result<ImportResult>> {
    const run = () => this.profileOp(() => this.importOnce());
    const p = this.imports.then(run, run);
    this.imports = p.catch(() => undefined);
    return p;
  }

  private async importOnce(): Promise<Result<ImportResult>> {
    const cat = await this.modelCatalog();
    if (!cat.ok) return cat;
    const { profiles } = await this.d.client.listModelProfiles();
    const taken = new Set(profiles.map((p) => p.name));
    const used = new Set(profiles.map((p) => p.agent + '\u0000' + p.model));
    const added: ModelProfile[] = [];
    const failed: { agent: string; reason: string }[] = [];
    let skipped = 0;
    for (const c of cat.value) {
      if (c.models.length === 0) {
        if (c.warning) failed.push({ agent: c.agent, reason: c.warning });
        continue;
      }
      for (const m of c.models) {
        if (!m.main || used.has(c.agent + '\u0000' + m.id)) {
          skipped++;
          continue;
        }
        const name = uniqueProfileName(importProfileName(c.agent, m.id), taken);
        if (!PROFILE_NAME_RE.test(name)) {
          skipped++;
          continue;
        }
        try {
          added.push(await this.d.client.createModelProfile({
            name, agent: c.agent, model: m.id, description: m.description || m.name, enabled: false,
          }));
          taken.add(name);
          used.add(c.agent + '\u0000' + m.id);
        } catch (err) {
          failed.push({ agent: c.agent, reason: `${m.id}: ${(err as Error).message}` });
        }
      }
    }
    return ok({ added, skipped, failed });
  }
}

// Refused carries a refusal out of a store update, so the update writes
// nothing and the caller still gets the Result.
// tmuxTaken: what the human reads when a live tmux session outside hopp
// holds the agent's name.
function tmuxTaken(name: string): string {
  return `A tmux session named ${name} already runs outside hopp. Choose another name, or close that session.`;
}

// samePipeline: the same name and stages, whatever the times say.
function samePipeline(a: Pipeline, b: Pipeline): boolean {
  const shape = (p: Pipeline) => JSON.stringify([p.name, p.stages.map((s) => [s.id, s.name, s.does, s.result, s.substages, s.approval])]);
  return shape(a) === shape(b);
}

function definedOnly<T extends object>(o: T): Partial<T> {
  return Object.fromEntries(Object.entries(o).filter(([, v]) => v !== undefined)) as Partial<T>;
}

class Refused<T> extends Error {
  constructor(readonly result: Result<T>) {
    super('refused');
  }
}

function refusedResult<T>(err: unknown): Result<T> {
  if (err instanceof Refused) return err.result as Result<T>;
  throw err;
}
