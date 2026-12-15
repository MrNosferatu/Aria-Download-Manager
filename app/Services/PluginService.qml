pragma Singleton

import QtQuick
import Quickshell
import qs.Common

// Stand-in for DMS's PluginService: the widget saves its own small choices
// (sort order, pane width…) through it.
Singleton {
    function savePluginData(pluginId, key, value) {
        SettingsData.set(pluginId, key, value)
        return true
    }

    function loadPluginData(pluginId, key, fallback) {
        const mine = SettingsData.pluginSettings[pluginId] || {}
        return mine[key] !== undefined ? mine[key] : fallback
    }
}
