// HEAD changes reported by the built-in Git extension (vscode.git, API
// version 1): Repository.state.onDidChange.
import * as vscode from "vscode";

import { EVENTS_MAX_BRANCH_BYTES, EVENTS_MAX_PATH_BYTES } from "../protocol";
import { relativeTo } from "./paths";
import type { EventSink, Stoppable } from "./queue";

/** An event as the Git extension's API gives it. */
export type GitEvent<T> = (listener: (e: T) => void) => { dispose(): void };

/** The part of the vscode.git extension API (version 1) used here. */
export interface GitExtension {
  readonly enabled: boolean;
  getAPI(version: 1): GitAPI;
}

export interface GitAPI {
  readonly repositories: readonly Repository[];
  readonly onDidOpenRepository: GitEvent<Repository>;
  readonly onDidCloseRepository: GitEvent<Repository>;
}

export interface Repository {
  readonly rootUri: { readonly scheme: string; readonly fsPath: string };
  readonly state: RepositoryState;
}

export interface RepositoryState {
  readonly HEAD: Branch | undefined;
  readonly onDidChange: GitEvent<void>;
}

export interface Branch {
  readonly name?: string | undefined;
  readonly commit?: string | undefined;
}

const COMMIT = /^(?:[0-9a-f]{40}|[0-9a-f]{64})$/;

/**
 * Sends a change of HEAD (branch or commit) of each repository to every
 * workspace folder the repository holds or is inside. The state a
 * repository starts with, and the first HEAD it learns, are not changes.
 */
export function watchGit(
  api: GitAPI,
  sink: EventSink,
  folders: () => readonly string[],
  now: () => number,
): Stoppable {
  const watched = new Map<Repository, Stoppable>();

  const emit = (repo: Repository) => {
    if (repo.rootUri.scheme !== "file") return;
    const at = now();
    const name = repo.state.HEAD?.name ?? "";
    const branch = Buffer.byteLength(name) > EVENTS_MAX_BRANCH_BYTES || name.includes("\0") ? "" : name;
    const head = repo.state.HEAD?.commit ?? "";
    const commit = COMMIT.test(head) ? head : "";
    const repoRoot = repo.rootUri.fsPath;
    for (const root of folders()) {
      // The repository is the folder or inside it, or the folder is inside the repository.
      const rel = relativeTo(root, repoRoot) ?? (relativeTo(repoRoot, root) === undefined ? undefined : "");
      if (rel === undefined || Buffer.byteLength(rel) > EVENTS_MAX_PATH_BYTES) continue;
      sink.push(root, { kind: "git", event: { at_ms: at, repo: rel, branch, commit } });
    }
  };

  const open = (repo: Repository) => {
    if (watched.has(repo)) return;
    const key = () => (repo.state.HEAD === undefined ? undefined : `${repo.state.HEAD.name ?? ""}\0${repo.state.HEAD.commit ?? ""}`);
    let last = key();
    watched.set(
      repo,
      repo.state.onDidChange(() => {
        const next = key();
        if (next === last) return;
        const first = last === undefined;
        last = next;
        if (!first && next !== undefined) emit(repo);
      }),
    );
  };
  const close = (repo: Repository) => {
    watched.get(repo)?.dispose();
    watched.delete(repo);
  };

  for (const repo of api.repositories) open(repo);
  const onOpen = api.onDidOpenRepository(open);
  const onClose = api.onDidCloseRepository(close);
  return {
    dispose: () => {
      onOpen.dispose();
      onClose.dispose();
      for (const repo of [...watched.keys()]) close(repo);
    },
  };
}

/** The Git extension's API, or undefined when it is missing, disabled or fails to start. */
export async function gitAPI(): Promise<GitAPI | undefined> {
  const ext = vscode.extensions.getExtension<GitExtension>("vscode.git");
  if (ext === undefined) return undefined;
  try {
    const exports = ext.isActive ? ext.exports : await ext.activate();
    return exports.enabled ? exports.getAPI(1) : undefined;
  } catch {
    return undefined;
  }
}
