using System;
using System.Collections.Generic;
using System.IO;
using System.Linq;
using System.Runtime.InteropServices;
using System.Threading;
using Microsoft.Win32.SafeHandles;

namespace XinhuSync
{
    internal sealed class WatchBinding
    {
        public string UnitId { get; set; }
        public string Path { get; set; }
        public string Profile { get; set; }
        public bool LocalFilesDeleted { get; set; }
    }

    internal sealed class WatchReport
    {
        public WatchBinding[] Bindings { get; set; }
        public Dictionary<string,string> Checked { get; set; }
    }

    // Clean tokens live only as long as the same physical directory remains
    // under continuous observation. Go separately checks the binding and base.
    internal sealed class SourceEvents : IDisposable
    {
        internal sealed class Pass
        {
            internal readonly Dictionary<string, long> Revisions = new Dictionary<string, long>();
            internal readonly Dictionary<string, string> Clean = new Dictionary<string, string>();
        }

        [StructLayout(LayoutKind.Sequential)]
        struct DirectoryIdentity { public ulong Volume, Low, High; }

        [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
        static extern SafeFileHandle CreateFile(string path, uint access, FileShare share,
            IntPtr security, FileMode creation, uint flags, IntPtr template);

        [DllImport("kernel32.dll", SetLastError = true)]
        static extern bool GetFileInformationByHandleEx(SafeFileHandle file, int kind,
            out DirectoryIdentity info, uint size);

        static bool Identity(string directory, out DirectoryIdentity id)
        {
            id = new DirectoryIdentity();
            // A disconnected SMB watcher does not guarantee complete events.
            string root = Path.GetPathRoot(directory);
            if (String.IsNullOrEmpty(root) || root.StartsWith(@"\\") ||
                new DriveInfo(root).DriveType != DriveType.Fixed) return false;
            const uint backupSemantics = 0x02000000;
            using (var handle = CreateFile(directory, 0, FileShare.ReadWrite | FileShare.Delete,
                IntPtr.Zero, FileMode.Open, backupSemantics, IntPtr.Zero))
                return !handle.IsInvalid && GetFileInformationByHandleEx(handle, 18, out id, 24);
        }

        sealed class Source : IDisposable
        {
            internal string PathName, Profile, Directory, Token;
            internal DirectoryIdentity Identity;
            internal DateTime Checked;
            internal long Revision;
            internal int Lost;
            internal FileSystemWatcher Watcher;

            internal void Changed(object sender, FileSystemEventArgs change)
            {
                if (Relevant(change.FullPath)) Interlocked.Increment(ref Revision);
            }

            internal void Renamed(object sender, RenamedEventArgs change)
            {
                if (Relevant(change.OldFullPath) || Relevant(change.FullPath))
                    Interlocked.Increment(ref Revision);
            }

            bool Relevant(string path)
            {
                if (Profile == "file")
                    return String.Equals(path, PathName, StringComparison.OrdinalIgnoreCase);
                if (Profile != "codex") return true;
                string prefix = Directory.TrimEnd(System.IO.Path.DirectorySeparatorChar) + System.IO.Path.DirectorySeparatorChar;
                if (!path.StartsWith(prefix, StringComparison.OrdinalIgnoreCase)) return true;
                string part = path.Substring(prefix.Length).Split(System.IO.Path.DirectorySeparatorChar)[0];
                return part == "history.jsonl" || part == "session_index.jsonl" ||
                       part == "sessions" || part == "archived_sessions" ||
                       String.Equals(path, PathName, StringComparison.OrdinalIgnoreCase);
            }

            internal void Error(object sender, ErrorEventArgs error) { Interlocked.Exchange(ref Lost, 1); }

            public void Dispose() { if (Watcher != null) Watcher.Dispose(); }
        }

        readonly Dictionary<string,Source> sources = new Dictionary<string,Source>();

        static bool Current(Source s)
        {
            if (Volatile.Read(ref s.Lost) != 0) return false;
            try {
                DirectoryIdentity id;
                return Identity(s.Directory, out id) && id.Equals(s.Identity);
            } catch (IOException) { return false; }
              catch (UnauthorizedAccessException) { return false; }
              catch (System.Security.SecurityException) { return false; }
        }

        public Pass Begin(bool manual)
        {
            var pass = new Pass();
            DateTime now = DateTime.UtcNow;
            foreach (var item in sources.ToArray()) {
                Source s = item.Value;
                if (!Current(s)) {
                    s.Dispose();
                    sources.Remove(item.Key);
                    continue;
                }
                long revision = Interlocked.Read(ref s.Revision);
                pass.Revisions[item.Key] = revision;
                if (!manual && s.Token != null && s.Checked <= now && now - s.Checked < TimeSpan.FromDays(1)
                    && revision == 0)
                    pass.Clean[item.Key] = s.Token;
            }
            return pass;
        }

        static Source Subscribe(string path, string profile)
        {
            var s = new Source { PathName = path, Profile = profile,
                Directory = profile == "file" ? Path.GetDirectoryName(path) : path };
            try {
                if (!Identity(s.Directory, out s.Identity)) return null;
                s.Watcher = new FileSystemWatcher(s.Directory) {
                    IncludeSubdirectories = profile != "file",
                    NotifyFilter = NotifyFilters.FileName | NotifyFilters.DirectoryName | NotifyFilters.LastWrite |
                                   NotifyFilters.Size | NotifyFilters.Attributes | NotifyFilters.Security | NotifyFilters.CreationTime
                };
                s.Watcher.Created += s.Changed;
                s.Watcher.Changed += s.Changed;
                s.Watcher.Deleted += s.Changed;
                s.Watcher.Renamed += s.Renamed;
                s.Watcher.Error += s.Error;
                s.Watcher.EnableRaisingEvents = true;
                if (Current(s)) return s;
            } catch (IOException) { }
              catch (ArgumentException) { }
              catch (UnauthorizedAccessException) { }
              catch (System.Security.SecurityException) { }
            s.Dispose();
            return null;
        }

        public void Complete(Pass pass, WatchReport report)
        {
            if (report == null || report.Bindings == null || report.Checked == null) {
                Dispose();
                return;
            }
            var live = new HashSet<string>();
            foreach (var b in report.Bindings) {
                if (b.LocalFilesDeleted) continue;
                string id = b.UnitId, path = b.Path, profile = b.Profile;
                live.Add(id);
                Source s;
                sources.TryGetValue(id, out s);
                if (s == null || s.PathName != path || s.Profile != profile || Volatile.Read(ref s.Lost) != 0) {
                    if (s != null) { s.Dispose(); sources.Remove(id); }
                    s = Subscribe(path, profile);
                    if (s != null) sources[id] = s;
                    continue;  // A scan that started before the watcher is never acknowledged.
                }
                string token;
                long start;
                if (report.Checked.TryGetValue(id, out token) && pass.Revisions.TryGetValue(id, out start)
                    && Interlocked.CompareExchange(ref s.Revision, 0, start) == start) {
                    s.Token = token;
                    s.Checked = DateTime.UtcNow;
                }
            }
            foreach (var id in sources.Keys.Where(k => !live.Contains(k)).ToArray()) {
                sources[id].Dispose();
                sources.Remove(id);
            }
        }

        public void Dispose()
        {
            foreach (Source s in sources.Values) s.Dispose();
            sources.Clear();
        }
    }
}
