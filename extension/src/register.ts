// The registration flow (P1-FR-01, P1-FR-02, P1-FR-04, Phase 1 section 5.1):
// probe each folder of the window, offer to protect it, ask the secret
// question, register it, and remember the answer per folder. Free of
// `vscode`; the extension passes callbacks for the UI.

import { CONNECTION_CLOSED, NotSentError, RpcError } from "./daemon/rpc";
import {
  ErrorCode,
  Method,
  type StoreDamagedData,
  type StorePermissionsData,
  type UnsupportedFilesystemData,
  type WorkspaceProbeParams,
  type WorkspaceProbeResult,
  type WorkspaceRegisterParams,
  type WorkspaceRegisterResult,
} from "./protocol";
import { formatBytes } from "./purge";

export interface Folder {
  name: string;
  /** The folder as opened (`uri.fsPath`). */
  path: string;
}

/** The answer remembered per folder (P1-FR-01): "Protect" with its secret answer, or "Never". */
export type Decision = { decision: "protect"; protectSecrets: boolean } | { decision: "never" };

export interface RegisterDeps {
  folders(): readonly Folder[];
  /** Whether the daemon connection is up; a call lost with it is retried by the next connection. */
  connected(): boolean;
  request<R>(method: string, params: unknown, timeoutMs?: number): Promise<R>;
  decisions(): Readonly<Record<string, Decision>>;
  saveDecisions(decisions: Record<string, Decision>): Promise<void>;
  /** `rewindspace.protectSecrets` for the folder: true, false or null (ask). */
  protectSecrets(folder: Folder): boolean | null;
  /** A notification with buttons; the button pressed, or undefined when dismissed. */
  ask(message: string, buttons: readonly string[]): Promise<string | undefined>;
  warn(message: string): void;
  error(message: string): void;
  /** Called after each successful workspace.register, also a silent one. */
  registered(folder: Folder, workspaceId: string): Promise<void>;
}

export const PROBE_TIMEOUT_MS = 30_000;
export const REGISTER_TIMEOUT_MS = 30_000;

export const SECRET_PROMPT = "Protect secret files? They are stored encrypted on this machine only.";

/**
 * Runs the registration flow for the folders of one window. A session is
 * the life of the Registrar: "Not now" and messages are once per session,
 * "Protect" and "Never" are remembered across sessions (deps.decisions).
 */
export class Registrar {
  private readonly ids = new Map<string, string>();
  /** Folders offered or explained in this session. */
  private readonly offered = new Set<string>();
  /** Messages shown in this session. */
  private readonly shown = new Set<string>();
  private registering: Promise<void> = Promise.resolve();
  private offering: Promise<void> = Promise.resolve();

  constructor(private readonly deps: RegisterDeps) {}

  /**
   * Registers the folders answered "Protect", and offers the undecided
   * ones one folder at a time. The offers have their own queue, so a
   * prompt left open never holds up the registrations of a later sync,
   * and a reconnect during a prompt does not ask twice. A failed run does
   * not stop the next one.
   */
  sync(): Promise<void> {
    this.registering = this.registering.catch(ignore).then(() => this.registerRemembered());
    this.offering = this.offering.catch(ignore).then(() => this.offerUndecided());
    return Promise.all([this.registering, this.offering]).then(ignore);
  }

  /** The workspace id of a folder registered in this session. */
  workspaceId(path: string): string | undefined {
    return this.ids.get(path);
  }

  /** Keeps a protectSecrets value the daemon accepted, for the next registration. */
  async rememberSecrets(path: string, value: boolean): Promise<void> {
    const decisions = { ...this.deps.decisions() };
    const d = decisions[path];
    if (d?.decision !== "protect" || d.protectSecrets === value) return;
    decisions[path] = { decision: "protect", protectSecrets: value };
    await this.deps.saveDecisions(decisions);
  }

  /** Forgets the workspace id of a folder that left the window. */
  forget(path: string): void {
    this.ids.delete(path);
  }

  private async registerRemembered(): Promise<void> {
    for (const folder of this.deps.folders()) {
      const d = this.deps.decisions()[folder.path];
      if (d?.decision === "protect") await this.register(folder, this.deps.protectSecrets(folder) ?? d.protectSecrets);
    }
  }

  private async offerUndecided(): Promise<void> {
    const folders = this.deps.folders();
    for (const folder of folders) {
      if (this.deps.decisions()[folder.path] === undefined && !this.offered.has(folder.path)) {
        await this.offer(folder, folders.length > 1);
      }
    }
  }

  /** Probes the folder and asks (Phase 1 section 5.1). */
  private async offer(folder: Folder, multiRoot: boolean): Promise<void> {
    let probe: WorkspaceProbeResult;
    try {
      probe = await this.deps.request<WorkspaceProbeResult>(
        Method.WorkspaceProbe,
        { root: folder.path } satisfies WorkspaceProbeParams,
        PROBE_TIMEOUT_MS,
      );
    } catch (err) {
      // Not offered yet: the next sync probes again.
      if (this.lostConnection(err)) return;
      // A denied folder says why (spec section 7).
      const refusal = registrationRefusal(err, folder.path);
      if (refusal !== undefined) this.once(refusal.kind, refusal.text);
      else this.once("error", `Rewindspace could not check ${folder.name}: ${message(err)}`);
      return;
    }
    this.offered.add(folder.path);
    if (!probe.supported) {
      this.once("warn", `Rewindspace cannot protect ${folder.path}: ${probe.reason ?? `${probe.fs_type} is not supported`}`);
      return;
    }
    const e = probe.estimate ?? { files: 0, bytes: 0, partial: true };
    const answer = await this.deps.ask(protectPrompt(folder, multiRoot, e.files, e.bytes, e.partial), [
      "Protect",
      "Not now",
      "Never",
    ]);
    if (answer === "Never") {
      await this.decide(folder, { decision: "never" });
      return;
    }
    if (answer !== "Protect") return; // "Not now" or dismissed: offered again next session
    // Spec 1.4: asked once; no answer keeps secret files excluded.
    const protectSecrets =
      this.deps.protectSecrets(folder) ?? (await this.deps.ask(SECRET_PROMPT, ["Yes", "No"])) === "Yes";
    await this.decide(folder, { decision: "protect", protectSecrets });
    await this.register(folder, protectSecrets);
  }

  private async decide(folder: Folder, d: Decision): Promise<void> {
    await this.deps.saveDecisions({ ...this.deps.decisions(), [folder.path]: d });
  }

  private async register(folder: Folder, protectSecrets: boolean): Promise<void> {
    let result: WorkspaceRegisterResult;
    try {
      result = await this.deps.request<WorkspaceRegisterResult>(
        Method.WorkspaceRegister,
        { root: folder.path, protect_secrets: protectSecrets } satisfies WorkspaceRegisterParams,
        REGISTER_TIMEOUT_MS,
      );
    } catch (err) {
      this.refused(folder, err);
      return;
    }
    this.ids.set(folder.path, result.workspace_id);
    await this.deps.registered(folder, result.workspace_id);
  }

  /**
   * A call lost with the connection, which the next connection's sync retries.
   * A call the closing connection rejects, or one not sent for want of a
   * connection, counts even while the client still says connected: the rpc
   * rejects its calls on the socket close before the client leaves
   * "connected", and a disposed client never leaves it (issue #182, review S1).
   */
  private lostConnection(err: unknown): boolean {
    if (err instanceof RpcError) return false;
    if (err instanceof NotSentError) return true;
    return !this.deps.connected() || (err instanceof Error && err.message === CONNECTION_CLOSED);
  }

  /** The EXPERIENCE copy of a refused registration. */
  private refused(folder: Folder, err: unknown): void {
    if (this.lostConnection(err)) return;
    const r = registrationRefusal(err, folder.path);
    if (r !== undefined) this.once(r.kind, r.text);
    else this.once("error", `Rewindspace could not protect ${folder.name}: ${message(err)}`);
  }

  /** Shows a message at most once per session. */
  private once(kind: "warn" | "error", text: string): void {
    if (this.shown.has(text)) return;
    this.shown.add(text);
    this.deps[kind](text);
  }
}

function ignore(): void {
  // A failed run was reported by the call that started it.
}

/**
 * The EXPERIENCE copy of a workspace.register refusal (spec 6.3: a refused
 * filesystem says why), and whether it is a warning or an error; undefined
 * for any other error. The restore demo shows it too (T1.7.7 review S2).
 */
export function registrationRefusal(err: unknown, root: string): { kind: "warn" | "error"; text: string } | undefined {
  if (!(err instanceof RpcError)) return undefined;
  const data = (err.data ?? {}) as Partial<UnsupportedFilesystemData & StoreDamagedData & StorePermissionsData>;
  switch (err.code) {
    case ErrorCode.UnsupportedFilesystem:
      return { kind: "warn", text: `Rewindspace cannot protect ${data.root ?? root}: ${data.reason ?? err.message}` };
    case ErrorCode.StoreDamaged:
      return data.reason === "workspace_unreadable"
        ? {
            kind: "warn",
            text: "Rewindspace cannot protect this folder yet: a workspace database in its history store cannot be read. Folders already protected are not affected.",
          }
        : {
            kind: "error",
            text: "Rewindspace is not capturing changes: its history store is damaged (store.toml is missing or not valid). Nothing in it was changed.",
          };
    case ErrorCode.FolderAccessDenied:
      return {
        kind: "warn",
        text: `Rewindspace cannot protect ${data.root ?? root}: macOS does not let it read this folder. Allow access in System Settings, Privacy & Security.`,
      };
    case ErrorCode.StorePermissions:
      return {
        kind: "error",
        text: `Rewindspace refused its history store: ${data.path ?? "a folder or file"} is open to other users or cannot be checked. Nothing in it was changed.`,
      };
  }
  return undefined;
}

function message(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

/** The "Protect this folder?" copy of EXPERIENCE; a multi-root window names the folder. */
export function protectPrompt(folder: Folder, multiRoot: boolean, files: number, bytes: number, partial: boolean): string {
  const subject = multiRoot ? `the folder ${folder.name}` : "this folder";
  const count = `${files.toLocaleString("en-US")} ${files === 1 ? "file" : "files"}, ${formatBytes(bytes)}`;
  return partial ? `Protect ${subject}? More than ${count} so far.` : `Protect ${subject}? About ${count}.`;
}
