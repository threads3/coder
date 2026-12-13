'use strict';

const { contextBridge } = require('electron');

// The preload bridge is intentionally capability-only. It tells the shared
// web console that Electron's main process will authenticate loopback API
// requests, but it never exposes the operator token, service paths, or any
// privileged Node/Electron primitive to renderer JavaScript.
contextBridge.exposeInMainWorld('coderDesktop', Object.freeze({
  enabled: true,
  platform: process.platform,
}));
