"""Uses distribyted as a qBittorrent client does, through the qbittorrent-api library.

TestQBittorrent_PythonClient starts distribyted and passes what this needs as JSON.
"""

import json
import sys
import time

import qbittorrentapi

args = json.loads(sys.argv[1])


def equal(what, got, want):
    if got != want:
        sys.exit(f"{what}: got {got!r}, want {want!r}")
    print("ok", what)


def refused(what, error, call):
    try:
        call()
    except error:
        print("ok", what)
        return
    sys.exit(f"{what}: expected {error.__name__}")


def client(password):
    return qbittorrentapi.Client(
        host=args["url"],
        username=args["user"],
        password=password,
        # a request that's retried would hide one that failed
        HTTPADAPTER_ARGS={"max_retries": 0},
        REQUESTS_ARGS={"timeout": 30},
    )


refused(
    "a wrong password",
    qbittorrentapi.LoginFailed,
    client(args["password"] + "x").auth_log_in,
)
qb = client(args["password"])
qb.auth_log_in()
equal("logged in", qb.is_logged_in, True)
equal("version", (qb.app_version(), qb.app_web_api_version()), ("v4.3.5", "2.8.19"))
equal("DHT", qb.app_preferences()["dht"], True)

# a .torrent file, a magnet whose peer sends its metadata, and one that nobody has
pack, single, lonely = args["pack"], args["single"], args["lonely"]
equal("add a file", qb.torrents_add(torrent_files=args["pack_file"], category="shows"), "Ok.")
with open(args["pack_file"], "rb") as f:
    equal("add its bytes", qb.torrents_add(torrent_files=f.read(), category="shows"), "Ok.")
equal("add a magnet", qb.torrents_add(urls=args["single_magnet"], category="films"), "Ok.")
equal(
    "add a magnet without peers",
    qb.torrents_add(urls=f"magnet:?xt=urn:btih:{lonely}", category="films"),
    "Ok.",
)

# its peer may take longer than the add waited
deadline = time.time() + 30
while qb.torrents_info(torrent_hashes=single)[0].state == "metaDL" and time.time() < deadline:
    time.sleep(0.2)


def listed(**params):
    return [t.hash for t in qb.torrents_info(**params)]


# not complete until their files are chosen, or some seconds later
states = {t.hash: t.state for t in qb.torrents_info()}
equal("states at first", states, {pack: "downloading", single: "downloading", lonely: "metaDL"})
for torrent in (pack, single):
    qb.torrents_file_priority(torrent_hash=torrent, file_ids=[f.index for f in qb.torrents_files(torrent)], priority=1)
states = {t.hash: t.state for t in qb.torrents_info()}
equal("states", states, {pack: "uploading", single: "uploading", lonely: "metaDL"})
equal("hashes", listed(torrent_hashes=[single.upper(), pack], sort="category"), [single, pack])
equal("an unknown hash", listed(torrent_hashes="0" * 40), [])
equal("filter downloading", listed(status_filter="downloading"), [lonely])
equal("filter completed", listed(status_filter="completed", sort="category"), [single, pack])
equal("filter paused", listed(status_filter="paused"), [])
equal("category", listed(category="shows"), [pack])
equal("no category", listed(category=""), [])
by_size = [lonely, *sorted([pack, single], key=lambda h: args["sizes"][h])]
equal("sort", listed(sort="size"), by_size)
equal("reverse", listed(sort="size", reverse=True), by_size[::-1])
equal("limit and offset", listed(sort="size", limit=1, offset=1), by_size[1:2])
equal("negative offset", listed(sort="size", offset=-1), by_size[-1:])


def times():
    return {t.hash: (t.added_on, t.completion_on) for t in qb.torrents_info()}


before = times()
equal("added just now", all(abs(time.time() - t[0]) < 120 for t in before.values()), True)
time.sleep(1.5)
equal("times stay the same", times(), before)

properties = qb.torrents_properties(torrent_hash=pack)
equal("properties", (properties.hash, properties.save_path), (pack, "/fuse/shows"))
equal("addition date", properties.addition_date, before[pack][0])
equal("total size", properties.total_size, args["sizes"][pack])
refused(
    "properties of an unknown hash",
    qbittorrentapi.NotFound404Error,
    lambda: qb.torrents_properties(torrent_hash="0" * 40),
)


def files():
    return [(f.name, f.priority) for f in qb.torrents_files(torrent_hash=pack)]


one, two = args["pack_files"]
equal("files", files(), [(one, 1), (two, 1)])
qb.torrents_file_priority(torrent_hash=pack, file_ids=1, priority=0)
equal("a file left out", files(), [(one, 1), (two, 0)])

# the slower speeds, and the limits of whichever are in force
equal("slower at first", qb.transfer_speed_limits_mode(), "0")
qb.transfer_set_download_limit(limit=3 << 20)
qb.transfer_set_upload_limit(limit=1 << 20)
equal("limits", (qb.transfer_download_limit(), qb.transfer_upload_limit()), (3 << 20, 1 << 20))
qb.transfer_set_speed_limits_mode(intended_state=True)
equal("slower", qb.transfer_speed_limits_mode(), "1")
qb.transfer_set_download_limit(limit=512 << 10)
prefs = qb.app_preferences()
equal(
    "limits in the preferences",
    (prefs.dl_limit, prefs.up_limit, prefs.alt_dl_limit, prefs.alt_up_limit),
    (3 << 20, 1 << 20, 512 << 10, 0),
)
for state in (qb.transfer_info(), qb.sync_maindata().server_state):
    equal(
        "limits in force",
        (state.dl_rate_limit, state.up_rate_limit, state.use_alt_speed_limits),
        (512 << 10, 1 << 20, True),
    )
qb.transfer_toggle_speed_limits_mode(intended_state=False)
equal("usual again", qb.transfer_speed_limits_mode(), "0")
qb.app_set_preferences({"scheduler_enabled": True, "schedule_from_hour": 23, "schedule_from_min": 0})
equal("schedule", (qb.app_preferences().scheduler_enabled, qb.app_preferences().schedule_from_hour), (True, 23))
qb.app_set_preferences({"scheduler_enabled": False, "dl_limit": 0, "up_limit": 0, "alt_dl_limit": 0})

# paused, and on again
qb.torrents_pause(torrent_hashes="all")
states = {t.hash: t.state for t in qb.torrents_info()}
equal("paused", states, {pack: "pausedUP", single: "pausedUP", lonely: "pausedDL"})
equal("filter paused ones", sorted(listed(status_filter="paused")), sorted([pack, single, lonely]))
qb.torrents_resume(torrent_hashes=[pack, lonely])
states = {t.hash: t.state for t in qb.torrents_info()}
equal("resumed", states, {pack: "uploading", single: "pausedUP", lonely: "metaDL"})
qb.torrents_resume(torrent_hashes="all")

qb.torrents_delete(torrent_hashes=[pack, lonely], delete_files=True)
equal("deleted", listed(), [single])
