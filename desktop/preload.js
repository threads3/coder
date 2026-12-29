'use strict';

const { contextBridge, ipcRenderer } = require('electron');

// The preload bridge is intentionally capability-only. It tells the shared
// web console that Electron's main process will authenticate loopback API
// requests, but it never exposes the operator token, service paths, or any
// privileged Node/Electron primitive to renderer JavaScript.
if (window.location.pathname === '/coder/console/') contextBridge.exposeInMainWorld('coderDesktop', Object.freeze({
  enabled: true,
  platform: process.platform,
  cloud: ['darwin', 'linux'].includes(process.platform) ? Object.freeze({
    chooseKey: language => ipcRenderer.invoke('cloud:action', 'choose-key', language),
    clearKey: () => ipcRenderer.invoke('cloud:action', 'clear-key'),
    connect: target => ipcRenderer.invoke('cloud:action', 'connect', target),
    disconnect: () => ipcRenderer.invoke('cloud:action', 'disconnect'),
    focus: () => ipcRenderer.invoke('cloud:action', 'focus'),
    status: () => ipcRenderer.invoke('cloud:action', 'status'),
    onChange(callback) {
      const listener = (_event, status) => callback(status);
      ipcRenderer.on('cloud:change', listener);
      return () => ipcRenderer.removeListener('cloud:change', listener);
    },
  }) : null,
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
