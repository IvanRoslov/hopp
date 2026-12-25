// The page's routes. The left column and the work area render from one.
import type { ShellError } from '../../shared/shell';

export type SettingsTab = 'projects' | 'models' | 'tools' | 'lessons';
// 'artifacts' is offered only by a task (see TaskView); an agent has none.
export type Panel = 'questions' | 'details' | 'artifacts' | null;
// The right-hand panels of a task with a pipeline (see feed/PipelineTaskView).
export type PipelinePanel = 'stages' | 'artifacts' | 'terminal' | 'details';

export type Route =
  | { k: 'newTask'; project?: string; brief?: string }
  | { k: 'newProject' }
  | { k: 'project'; slug: string }
  | { k: 'task'; id: string; panel?: Panel; session?: string; pipelinePanel?: PipelinePanel | null; focusAskId?: number }
  // error: what to say on the agent's page, from an action that ended there.
  | { k: 'agent'; name: string; panel?: Panel; error?: ShellError }
  | { k: 'newAgent' }
  | { k: 'pipelines'; id?: string }
  | { k: 'settings'; tab: SettingsTab };

export type Go = (r: Route) => void;
