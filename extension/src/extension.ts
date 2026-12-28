import { realpathSync } from "node:fs";
import { tmpdir } from "node:os";
import * as path from "node:path";

import * as vscode from "vscode";

import { createCheckpoint } from "./checkpoint";
import { DaemonClient } from "./daemon/client";
import { type DemoDeps, DemoRunner, cleanPendingDemos, demoRecords, nodeDemoFs, runDemo } from "./demo";
import { type FileHistoryView, registerFileHistory } from "./fileHistoryView";
import { daemonPaths, locateDaemon } from "./daemon/paths";
import { connectSocket, spawnDaemon } from "./daemon/spawn";
import { RiskyNotifier, resolveFolders, riskyAct } from "./notify/risky";
import { StatusNotifier, statusAct } from "./notify/status";
import {
  type ActionRiskyParams,
  Method,
  Notification,
  type RestoreProgressParams,
  type StatusChangedParams,
} from "./protocol";
import { type PauseDeps, pauseProtection, resumeProtection } from "./pause";
import { purgeHistory } from "./purge";
import { type Decision, type Folder, Registrar } from "./register";
import type { RestoreFlow } from "./restore/flow";
import { registerRestore } from "./restore/ui";
import { SETTING_DEFAULTS, SettingsSync } from "./settings";
import { startEventSources } from "./sources";
import { StatusTracker } from "./status/tracker";
import { STORAGE_VIEW, StatusUi } from "./status/ui";
import { type TimelineView, type TimelineWorkspace, registerTimeline } from "./timelineView";

/** globalState key of the answers to "Protect this folder?", by folder path (P1-FR-01). */
const DECISIONS_KEY = "rewindspace.folders";
/** globalState key of the notifications shown once and remembered (T1.7.6). */
const NOTIFIED_KEY = "rewindspace.notified";
/** globalState key of the restore demo workspaces whose cleanup is not done (T1.7.7 review S1). */
const DEMO_PENDING_KEY = "rewindspace.demoPending";

/** What activate returns, for the e2e tests: the Timeline view (T1.7.2), the File History view (T1.7.3) and the restore flow (T1.7.4). */
export interface ExtensionApi {
  timeline: TimelineView;
  fileHistory: FileHistoryView;
  restore: RestoreFlow;
}

// Activation stays synchronous and cheap (P0-NFR-01, < 200 ms): it creates
// the status bar item and starts the connection loop without waiting for it.
export function activate(context: vscode.ExtensionContext): ExtensionApi | undefined {
  // Status bar, Protection Report and Storage view (T1.7.5).
  const numberSetting = (p: string, key: string, fallback: number): number => {
    const folder = vscode.workspace.workspaceFolders?.find((f) => f.uri.fsPath === p);
    const v = vscode.workspace.getConfiguration("rewindspace", folder).get(key);
    return typeof v === "number" ? v : fallback;
  };
  // The retention the daemon accepted per folder, so a value it refused is
  // never shown (T1.7.5 review nit 3); the default until one is accepted.
  const retention = new Map<string, number>();
  // Degraded and Unprotected notifications (T1.7.6), and those shown once
  // for good, remembered in globalState.
  const notified = (): string[] => {
    const v = context.globalState.get<unknown>(NOTIFIED_KEY);
    return Array.isArray(v) ? v.filter((k): k is string => typeof k === "string") : [];
  };
  const statusNotes = new StatusNotifier({
    show: (severity, message, labels) =>
      Promise.resolve(
        severity === "error"
          ? vscode.window.showErrorMessage(message, ...labels)
          : vscode.window.showWarningMessage(message, ...labels),
      ),
    memory: {
      has: (key) => notified().includes(key),
      add: (key) => {
        context.globalState.update(NOTIFIED_KEY, [...notified(), key]).then(undefined, (err: unknown) => {
          void vscode.window.showErrorMessage(`Rewindspace could not remember a notification: ${String(err)}`);
        });
      },
    },
    act: (button, note) => {
      statusAct(button, note, {
        report: (section) => {
          ui.showReport(section);
        },
        openStorage: () => void vscode.commands.executeCommand(`${STORAGE_VIEW}.focus`),
        restart: () => {
          client.restart();
        },
        showLogs: () => {
          Promise.resolve()
            .then(() => vscode.window.showTextDocument(vscode.Uri.file(path.join(daemonPaths(process.env).logDir, "daemon.log"))))
            .catch((err: unknown) => {
              void vscode.window.showErrorMessage(`Rewindspace could not open its log: ${String(err)}`);
            });
        },
      });
    },
  });

  const windowFolders = () =>
    (vscode.workspace.workspaceFolders ?? [])
      .filter((f) => f.uri.scheme === "file")
      .map((f) => ({ name: f.name, path: f.uri.fsPath }));
  // The Timeline's Paused and Catching up rows follow the status too
  // (T1.7.8); the view is created further down, once registration exists.
  let statusChanged: () => void = () => undefined;
  const tracker = new StatusTracker({
    request: (method, params) => client.request(method, params),
    changed: () => {
      ui.render();
      statusNotes.update(windowFolders().map((f) => ({ name: f.name, path: f.path, status: tracker.status(f.path) })));
      statusChanged();
    },
  });
  const ui = new StatusUi({
    folders: windowFolders,
    tracker,
    retentionDays: (p) => retention.get(p) ?? Number(SETTING_DEFAULTS.retentionDays),
    maxFileMiB: (p) => numberSetting(p, "maxFileSizeMiB", 32),
    now: () => new Date(),
  });
  context.subscriptions.push(
    tracker,
    ui,
    vscode.commands.registerCommand("rewindspace.showReport", () => {
      ui.showReport();
    }),
    vscode.commands.registerCommand("rewindspace.openStorage", () =>
      vscode.commands.executeCommand(`${STORAGE_VIEW}.focus`),
    ),
  );

  const binary = locateDaemon(context.extensionPath);
  if (binary === undefined) {
    tracker.setConnection("not running");
    void vscode.window.showErrorMessage("This platform is not supported yet");
    return;
  }
  // One snapshot, so the socket the extension connects to and the
  // environment the daemon starts with always agree.
  const env = { ...process.env };
  let socket: string;
  try {
    socket = daemonPaths(env).socket;
  } catch (err) {
    tracker.setConnection("not running");
    void vscode.window.showErrorMessage(`Rewindspace: ${(err as Error).message}`);
    return;
  }

  // Risky actions (P1-FR-46, P1-FR-93). The Timeline view shows the badge
  // and the action; Restore and Resume and review open the restore preview (T1.7.4).
  const risky = new RiskyNotifier({
    now: () => Date.now(),
    show: (message, labels) => Promise.resolve(vscode.window.showWarningMessage(message, ...labels)),
    badge: (n) => {
      timeline.setBadge(n);
    },
    folders: () =>
      resolveFolders(
        (vscode.workspace.workspaceFolders ?? []).map((f) => f.uri.fsPath),
        (p) => realpathSync.native(p),
      ),
    act: (button, note) => {
      riskyAct(button, note, {
        resume: (workspaceId) => {
          client.request(Method.WorkspaceResume, { workspace_id: workspaceId }).catch((err: unknown) => {
            void vscode.window.showErrorMessage(`Rewindspace could not resume protection: ${String(err)}`);
          });
        },
        show: (n) => void timeline.reveal(n.workspace_id, n.action_id),
        report: (section) => {
          ui.showReport(section);
        },
        restore: (n) => void restore.flow.fromRisky(n),
        review: (n) => void restore.flow.reviewPaused(n),
      });
    },
  });

  // Registration (P1-FR-01, P1-FR-04) and settings delivery (T1.2.15, T1.7.1).
  // Each connection registers the folders again, which also sends every
  // setting again, so a daemon restart or a change made while disconnected
  // is never missed.
  const workspaceFolder = (p: string) => vscode.workspace.workspaceFolders?.find((f) => f.uri.fsPath === p);
  const setting = (p: string, key: string): unknown =>
    vscode.workspace.getConfiguration("rewindspace", workspaceFolder(p)).get(key);
  const settings = new SettingsSync({
    read: setting,
    request: (method, params) => client.request(method, params),
    warn: (message) => void vscode.window.showWarningMessage(message),
    applied: (folder, key, value) => {
      if (key === "retentionDays" && typeof value === "number") {
        retention.set(folder, value);
        ui.render();
      }
      if (key === "protectSecrets" && typeof value === "boolean") {
        registrar.rememberSecrets(folder, value).catch((err: unknown) => {
          void vscode.window.showErrorMessage(`Rewindspace could not remember the protectSecrets answer: ${String(err)}`);
        });
      }
    },
  });
  const registrar = new Registrar({
    folders: (): Folder[] =>
      (vscode.workspace.workspaceFolders ?? [])
        .filter((f) => f.uri.scheme === "file")
        .map((f) => ({ name: f.name, path: f.uri.fsPath })),
    connected: () => client.state === "connected",
    request: (method, params, timeoutMs) => client.request(method, params, timeoutMs),
    decisions: () => context.globalState.get<Record<string, Decision>>(DECISIONS_KEY) ?? {},
    saveDecisions: (d) => Promise.resolve(context.globalState.update(DECISIONS_KEY, d)),
    protectSecrets: (folder) => {
      const v = setting(folder.path, "protectSecrets");
      return typeof v === "boolean" ? v : null;
    },
    ask: (message, buttons) => Promise.resolve(vscode.window.showInformationMessage(message, ...buttons)),
    warn: (message) => void vscode.window.showWarningMessage(message),
    error: (message) => void vscode.window.showErrorMessage(message),
    registered: async (folder, workspaceId) => {
      tracker.track(folder.path, workspaceId);
      await settings.sendAll(folder.path, workspaceId);
      timeline.workspacesChanged();
      fileHistory.workspacesChanged();
    },
  });

  // The Timeline view (T1.7.2) lists the window's folders that registration protects.
  const protectedFolders = (): TimelineWorkspace[] =>
    (vscode.workspace.workspaceFolders ?? []).flatMap((f) => {
      const id = f.uri.scheme === "file" ? registrar.workspaceId(f.uri.fsPath) : undefined;
      return id === undefined ? [] : [{ id, name: f.name, path: f.uri.fsPath }];
    });
  const timeline = registerTimeline({
    request: (method, params, timeoutMs) => client.request(method, params, timeoutMs),
    workspaces: protectedFolders,
    status: (w) => tracker.status(w.path),
    now: () => Date.now(),
    opened: () => {
      risky.timelineOpened();
    },
    restores: (ws) => restore.flow.records(ws),
  });
  context.subscriptions.push(timeline);
  statusChanged = () => {
    timeline.statusChanged();
  };
  // The restore preview, progress and results (T1.7.4).
  const folderOf = (ws: string) =>
    (vscode.workspace.workspaceFolders ?? []).find((f) => f.uri.scheme === "file" && registrar.workspaceId(f.uri.fsPath) === ws);
  const restore = registerRestore({
    request: (method, params, timeoutMs) => client.request(method, params, timeoutMs),
    folderName: (ws) => folderOf(ws)?.name ?? ws,
    maxFileMiB: (ws) => {
      const f = folderOf(ws);
      return f === undefined ? 32 : numberSetting(f.uri.fsPath, "maxFileSizeMiB", 32);
    },
    timeline: () => timeline,
  });
  context.subscriptions.push(restore);
  // The File History view (T1.7.3); Restore This Version and Restore to a
  // copy go through the restore flow (T1.7.4).
  const fileHistory = registerFileHistory({
    request: (method, params, timeoutMs) => client.request(method, params, timeoutMs),
    workspaces: protectedFolders,
    now: () => Date.now(),
    restore: (target, toCopy) => restore.flow.restoreVersion(target, toCopy),
  });
  context.subscriptions.push(fileHistory);
  const syncFolders = () => {
    if (client.state !== "connected") return;
    registrar.sync().catch((err: unknown) => {
      void vscode.window.showErrorMessage(`Rewindspace could not protect the folders of this window: ${String(err)}`);
    });
  };
  context.subscriptions.push(
    vscode.workspace.onDidChangeConfiguration((e) => {
      if (e.affectsConfiguration("rewindspace")) {
        void settings.changed();
        ui.render();
      }
    }),
    vscode.workspace.onDidChangeWorkspaceFolders((e) => {
      for (const f of e.removed) {
        registrar.forget(f.uri.fsPath);
        settings.forget(f.uri.fsPath);
        tracker.untrack(f.uri.fsPath);
        retention.delete(f.uri.fsPath);
      }
      ui.render();
      if (e.removed.length > 0) {
        timeline.workspacesChanged();
        fileHistory.workspacesChanged();
      }
      if (e.added.length > 0) syncFolders();
    }),
  );

  // The restore demo (T1.7.7): its pending cleanups are kept in globalState
  // and done at each connection while no demo runs (review S1).
  const demos = new DemoRunner();
  const demoDeps: Omit<DemoDeps, "progress"> = {
    request: (method, params, timeoutMs) => client.request(method, params, timeoutMs),
    connected: () => client.state === "connected",
    tempDir: () => tmpdir(),
    fs: nodeDemoFs,
    pending: {
      list: () => demoRecords(context.globalState.get<unknown>(DEMO_PENDING_KEY)),
      save: (records) => Promise.resolve(context.globalState.update(DEMO_PENDING_KEY, records)),
    },
    sleep: (ms) => new Promise((resolve) => setTimeout(resolve, ms)),
    now: () => Date.now(),
    info: (message) => void vscode.window.showInformationMessage(message),
    error: (message) => void vscode.window.showErrorMessage(message),
  };
  const pkg = context.extension.packageJSON as { version?: unknown };
  const client = new DaemonClient(typeof pkg.version === "string" ? pkg.version : "0.0.0", {
    connect: () => connectSocket(socket),
    spawn: () => spawnDaemon(binary, env),
    onState: (state) => {
      tracker.setConnection(state);
      statusNotes.connection(state);
      if (state === "connected") {
        syncFolders();
        void restore.flow.connected();
        if (!demos.running) {
          cleanPendingDemos(demoDeps).catch((err: unknown) => {
            void vscode.window.showErrorMessage(`Rewindspace could not remove an earlier restore demo: ${String(err)}`);
          });
        }
      } else restore.flow.disconnected();
    },
    onError: (message) => {
      void vscode.window.showErrorMessage(message);
    },
    onNotification: (method, params) => {
      if (method === Notification.ActionRisky) {
        risky.notify(params as ActionRiskyParams);
        timeline.changed();
      }
      if (method === Notification.StatusChanged) tracker.notify(params as StatusChangedParams);
      if (method === Notification.RestoreProgress) restore.flow.progress(params as RestoreProgressParams);
    },
  });
  context.subscriptions.push(client);
  context.subscriptions.push(
    vscode.commands.registerCommand("rewindspace.purgeHistory", () =>
      purgeHistory({
        folders: () => (vscode.workspace.workspaceFolders ?? []).map((f) => ({ name: f.name, path: f.uri.fsPath })),
        pick: async (folders) =>
          (
            await vscode.window.showQuickPick(
              folders.map((f) => ({ label: f.name, description: f.path, folder: f })),
              { placeHolder: "Delete the history of which folder?" },
            )
          )?.folder,
        request: (method, params, timeoutMs) => client.request(method, params, timeoutMs),
        confirm: async (message, detail, button) =>
          (await vscode.window.showWarningMessage(message, { modal: true, detail }, button)) === button,
        info: (message) => void vscode.window.showInformationMessage(message),
        error: (message) => void vscode.window.showErrorMessage(message),
        // Restore ids start again in the new history: its restore rows go (T1.7.4 review S2).
        purged: (ws) => {
          restore.flow.forget(ws);
        },
      }),
    ),
  );
  // Pause Protection and Resume Protection (P1-FR-93, T1.7.8).
  const pauseDeps: PauseDeps = {
    folders: () =>
      (vscode.workspace.workspaceFolders ?? [])
        .filter((f) => f.uri.scheme === "file")
        .map((f) => ({ name: f.name, path: f.uri.fsPath })),
    workspaceId: (p) => registrar.workspaceId(p),
    connected: () => client.state === "connected",
    remembered: (p) => context.globalState.get<Record<string, Decision>>(DECISIONS_KEY)?.[p]?.decision === "protect",
    activeFolder: () => {
      const uri = vscode.window.activeTextEditor?.document.uri;
      return uri === undefined ? undefined : vscode.workspace.getWorkspaceFolder(uri)?.uri.fsPath;
    },
    pick: async (folders, placeHolder) =>
      (
        await vscode.window.showQuickPick(
          folders.map((f) => ({ label: f.name, description: f.path, folder: f })),
          { placeHolder },
        )
      )?.folder,
    request: (method, params, timeoutMs) => client.request(method, params, timeoutMs),
    info: (message, buttons) => Promise.resolve(vscode.window.showInformationMessage(message, ...buttons)),
    error: (message) => void vscode.window.showErrorMessage(message),
  };
  context.subscriptions.push(
    vscode.commands.registerCommand("rewindspace.pauseProtection", () => pauseProtection(pauseDeps)),
    // The Timeline's Paused row runs it inline with the row, which names the workspace.
    vscode.commands.registerCommand("rewindspace.resumeProtection", (row?: { type?: unknown; ws?: unknown }) =>
      resumeProtection(pauseDeps, row?.type === "paused" && typeof row.ws === "string" ? row.ws : undefined),
    ),
  );
  // Create Checkpoint (P1-FR-45, T1.7.9) chooses its folder as Pause Protection does.
  const checkpointsInFlight = new Set<string>();
  context.subscriptions.push(
    vscode.commands.registerCommand("rewindspace.createCheckpoint", () =>
      createCheckpoint({
        ...pauseDeps,
        input: (prompt, placeHolder) => Promise.resolve(vscode.window.showInputBox({ prompt, placeHolder })),
        warn: (message) => void vscode.window.showWarningMessage(message),
        refresh: () => timeline.refresh(),
        progress: (title, task) =>
          Promise.resolve(vscode.window.withProgress({ location: vscode.ProgressLocation.Notification, title }, task)),
        inFlight: checkpointsInFlight,
      }),
    ),
  );
  // The restore demo of the walkthrough (T1.7.7), one run at a time.
  context.subscriptions.push(
    vscode.commands.registerCommand("rewindspace.tryRestoreDemo", async () => {
      const run = demos.start(async () =>
        vscode.window.withProgress({ location: vscode.ProgressLocation.Notification, title: "Restore demo" }, (progress) =>
          runDemo({
            ...demoDeps,
            progress: (message) => {
              progress.report({ message });
            },
          }),
        ),
      );
      if (run === undefined) void vscode.window.showInformationMessage("The restore demo is already running.");
      else await run;
    }),
  );
  // Saves, terminal commands and Git HEAD changes, sent with events.ingest (T1.3.1).
  context.subscriptions.push(startEventSources((method, params) => client.request(method, params)));
  client.start();
  return { timeline, fileHistory, restore: restore.flow };
}

export function deactivate(): void {
  // Nothing to release: the daemon outlives the extension.
}
