'use strict';

const { contextBridge, ipcRenderer } = require('electron');

// The preload bridge is intentionally capability-only. It tells the shared
// web console that Electron's main process will authenticate loopback API
// requests, but it never exposes the operator token, service paths, or any
// privileged Node/Electron primitive to renderer JavaScript.
contextBridge.exposeInMainWorld('coderDesktop', Object.freeze({
  enabled: true,
  platform: process.platform,
  // Main-process navigation failures need product UI feedback without giving
  // the renderer a generic IPC or shell capability. This narrow event listener
  // carries only the already-visible URL and the opener's error string.
  onLinkError(callback) {
    if (typeof callback !== 'function') return () => {};
    const listener = (_event, details) => callback(details || {});
    ipcRenderer.on('coder-desktop:link-error', listener);
    return () => ipcRenderer.removeListener('coder-desktop:link-error', listener);
  },
}));
