import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeBridge, makeAgent, makeProject } from '../../../test/bridge';
import type { ShellBridge } from '../../shared/shell';

vi.mock('../terminal/Terminal', () => ({ Terminal: () => <div data-testid="terminal" /> }));
const { ShellApp } = await import('./ShellApp');

const flush = () =>
  act(async () => {
    await new Promise((r) => setTimeout(r, 0));
  });
const type = (el: HTMLElement, value: string) => fireEvent.change(el, { target: { value } });
const TMUX = 'A tmux session named cto already runs outside hopp. Choose another name, or close that session.';

beforeEach(() => localStorage.clear());
afterEach(cleanup);

async function open(seed: { mail?: Record<string, number>; foreignTmux?: string[]; agents?: string[] } = {}) {
  const f = fakeBridge({
    shell: { state: { projects: [makeProject('p')], agents: (seed.agents ?? ['cto']).map((n) => makeAgent(n)) }, mail: seed.mail, foreignTmux: seed.foreignTmux },
  });
  render(<ShellApp bridge={f.bridge} />);
  await flush();
  await flush();
  fireEvent.click(screen.getAllByTestId('agent-row')[0]!);
  await flush();
  return f;
}
const alertLine = () => screen.getByTestId('work-view').querySelector('.top-alert') as HTMLElement;

describe('an agent name a tmux session outside hopp holds', () => {
  it('New agent says so next to Name', async () => {
    const f = fakeBridge({ shell: { state: { projects: [makeProject('p')] }, foreignTmux: ['cto'] } });
    render(<ShellApp bridge={f.bridge} />);
    await flush();
    await flush();
    fireEvent.click(screen.getByText('New agent'));
    type(screen.getByLabelText('Name'), 'cto');
    type(screen.getByLabelText('Folder'), '/x');
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));
    await flush();
    const field = screen.getByLabelText('Name').closest('.field') as HTMLElement;
    expect(within(field).getByRole('alert').textContent).toBe(TMUX);
  });

  it('Start says it in words, with Rename and Remove agent beside it', async () => {
    await open({ foreignTmux: ['cto'] });
    fireEvent.click(screen.getByTestId('agent-start'));
    await flush();
    const alert = within(alertLine()).getByRole('alert');
    expect(alert.textContent).toContain(TMUX);
    expect(alert.textContent).not.toContain('session id is taken');
    expect(within(alert).getByRole('button', { name: 'Rename' })).toBeTruthy();
    expect(within(alert).getByRole('button', { name: 'Remove agent' })).toBeTruthy();
  });

  it('Rename from there opens the details with the new-name field', async () => {
    const f = await open({ foreignTmux: ['cto'] });
    fireEvent.click(screen.getByTestId('agent-start'));
    await flush();
    fireEvent.click(within(alertLine()).getByRole('button', { name: 'Rename' }));
    await flush();
    const form = screen.getByTestId('rename-agent');
    type(within(form).getByLabelText('New name'), 'boss');
    fireEvent.click(within(form).getByRole('button', { name: 'Rename' }));
    await flush();
    expect(f.shell!.renameAgent).toHaveBeenCalledWith('cto', 'boss');
    expect(screen.getByTestId('agent-details').textContent).toContain('boss');
    expect(screen.getByTestId('work-view').querySelector('.top .name')!.textContent).toBe('boss');
    expect(screen.getByTestId('work-status').textContent).toBe('Off');
  });
});

describe('a rename that left the reminders behind', () => {
  it('opens the agent under its new name and says so there', async () => {
    const f = await open();
    const rename = vi.mocked(f.shell!.renameAgent);
    const real = rename.getMockImplementation() as ShellBridge['renameAgent'];
    const message = 'The agent was renamed to boss, but its reminders were not moved: database is locked';
    rename.mockImplementationOnce(async (name, to) => {
      await real(name, to);
      return { ok: false, error: { code: 'reminders_not_moved', message } };
    });
    fireEvent.click(screen.getByTestId('actions-menu'));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Rename…' }));
    await flush();
    const form = screen.getByTestId('rename-agent');
    type(within(form).getByLabelText('New name'), 'boss');
    fireEvent.click(within(form).getByRole('button', { name: 'Rename' }));
    await flush();
    expect(screen.getByTestId('work-view').querySelector('.top .name')!.textContent).toBe('boss');
    expect(within(alertLine()).getByRole('alert').textContent).toContain(message);
  });
});

describe('remove', () => {
  it('there is no Remove beside Start; Remove agent in the menu says what waits', async () => {
    const f = await open({ mail: { cto: 2 } });
    expect(screen.queryByTestId('agent-remove')).toBeNull();
    fireEvent.click(screen.getByTestId('actions-menu'));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Remove agent' }));
    const ask = screen.getByRole('alertdialog', { name: /2 letters wait in its mailbox, so the mailbox stays/ });
    fireEvent.click(within(ask).getByRole('button', { name: 'Remove' }));
    await flush();
    expect(f.shell!.removeAgent).toHaveBeenCalledWith('cto');
  });

  it('Remove agent beside the tmux-name error asks first, on that line', async () => {
    const f = await open({ foreignTmux: ['cto'] });
    fireEvent.click(screen.getByTestId('agent-start'));
    await flush();
    fireEvent.click(within(alertLine()).getByRole('button', { name: 'Remove agent' }));
    const ask = within(alertLine()).getByRole('alertdialog');
    expect(ask.textContent).toContain('Remove cto? Its folder stays as it is.');
    fireEvent.click(within(ask).getByRole('button', { name: 'Remove' }));
    await flush();
    expect(f.shell!.removeAgent).toHaveBeenCalledWith('cto');
  });
});

describe('rename in Agent details', () => {
  const details = () => {
    fireEvent.click(screen.getByTestId('actions-menu'));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Agent details' }));
    return screen.getByTestId('agent-details');
  };

  it('a taken name is refused next to the field, as in New agent', async () => {
    const f = await open({ agents: ['cto', 'ops'] });
    fireEvent.click(within(details()).getByRole('button', { name: 'Rename' }));
    const form = screen.getByTestId('rename-agent');
    type(within(form).getByLabelText('New name'), 'ops');
    fireEvent.click(within(form).getByRole('button', { name: 'Rename' }));
    await flush();
    expect(within(form).getByRole('alert').textContent).toBe('An agent with this name exists.');
    expect(f.shell!.renameAgent).toHaveBeenCalledTimes(1);
  });

  it('with mail waiting it says the letters stay under the old name before renaming', async () => {
    const f = await open({ mail: { cto: 3 } });
    fireEvent.click(within(details()).getByRole('button', { name: 'Rename' }));
    const form = screen.getByTestId('rename-agent');
    type(within(form).getByLabelText('New name'), 'boss');
    fireEvent.click(within(form).getByRole('button', { name: 'Rename' }));
    await flush();
    expect(f.shell!.renameAgent).not.toHaveBeenCalled();
    expect(within(form).getByRole('status').textContent).toBe(
      '3 letters stay under the old name cto: hopp cannot move mail, and nothing is deleted. boss starts with an empty mailbox.',
    );
    fireEvent.click(within(form).getByRole('button', { name: 'Rename anyway' }));
    await flush();
    expect(f.shell!.renameAgent).toHaveBeenCalledWith('cto', 'boss');
  });

  it('a running agent cannot be renamed', async () => {
    const { makeSession } = await import('../../../test/fakeDaemon');
    const f = fakeBridge({ sessions: [makeSession('cto', { activity: 'active' })], shell: { state: { projects: [makeProject('p')], agents: [makeAgent('cto')] } } });
    render(<ShellApp bridge={f.bridge} />);
    await flush();
    await flush();
    fireEvent.click(screen.getByTestId('agent-row'));
    await flush();
    expect(within(details()).queryByRole('button', { name: 'Rename' })).toBeNull();
    fireEvent.click(screen.getByTestId('actions-menu'));
    expect(screen.queryByRole('menuitem', { name: 'Rename…' })).toBeNull();
  });
});
