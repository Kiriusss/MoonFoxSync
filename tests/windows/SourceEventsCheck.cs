// Compile with client/windows/SourceEvents.cs on Windows and run on a local fixed volume.
using System;
using System.Collections;
using System.Collections.Generic;
using System.Reflection;
using System.IO;
using System.Threading;
using XinhuSync;

class SourceEventsCheck
{
    static void Check(bool condition, string reason)
    {
        if (!condition) throw new Exception(reason);
    }

    static void Main()
    {
        string parent = Path.Combine(Path.GetTempPath(), Guid.NewGuid().ToString());
        string project = Path.Combine(parent, "project");
        Directory.CreateDirectory(project);
        try {
            var b = new WatchBinding { UnitId = "sample", Path = project, Profile = "project" };
            var report = new WatchReport { Bindings = new[] { b },
                Checked = new Dictionary<string,string> { { "sample", "base" } } };
            using (var events = new SourceEvents()) {
                events.Complete(events.Begin(false), report);
                Check(events.Begin(false).Clean.Count == 0, "unsupervised capture acknowledged");
                events.Complete(events.Begin(false), report);
                Check(events.Begin(false).Clean["sample"] == "base", "idle source did not skip");
                Check(events.Begin(true).Clean.Count == 0, "manual check skipped source");

                var beforeChange = events.Begin(false);
                File.WriteAllText(Path.Combine(project, "changed.txt"), "changed");
                Check(SpinWait.SpinUntil(() => events.Begin(false).Clean.Count == 0, 5000), "missed file event");
                events.Complete(beforeChange, report);
                Check(events.Begin(false).Clean.Count == 0, "concurrent edit lost on acknowledgement");

                // A clean pass re-establishes coverage. Moving the watched root
                // validates directory identity separately from child notifications.
                Thread.Sleep(200);
                events.Complete(events.Begin(false), report);
                Check(events.Begin(false).Clean.Count == 1, "dirty source never became eligible");
                Directory.Move(project, Path.Combine(parent, "previous"));
                Directory.CreateDirectory(project);
                Check(events.Begin(false).Clean.Count == 0, "replacement inherited old coverage");
                events.Complete(events.Begin(false), report);
                events.Complete(events.Begin(false), report);
                Check(events.Begin(false).Clean.Count == 1, "replacement watcher did not start");
                // Deliver the same deterministic callback as ReadDirectoryChangesW buffer overflow.
                const BindingFlags flags = BindingFlags.Instance | BindingFlags.NonPublic;
                var active = (IDictionary)typeof(SourceEvents).GetField("sources", flags).GetValue(events);
                object subscription = active["sample"];
                subscription.GetType().GetMethod("Error", flags).Invoke(subscription,
                    new object[] { null, new ErrorEventArgs(new InternalBufferOverflowException()) });
                Check(events.Begin(false).Clean.Count == 0, "overflow kept a clean token");
                events.Complete(events.Begin(false), report);
                Check(events.Begin(false).Clean.Count == 0, "new watcher reused previous scan");
                events.Complete(events.Begin(false), report);
                b.LocalFilesDeleted = true;
                events.Complete(events.Begin(false), report);
                Check(events.Begin(false).Clean.Count == 0, "released source retained watcher");
            }
        } finally { Directory.Delete(parent, true); }
        Console.WriteLine("Windows source observation checks passed.");
    }
}
