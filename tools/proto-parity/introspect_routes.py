"""只读内省：导入 cedar-stack 现行 app，枚举有效路由表（installer 替换后）。

FastAPI 0.162 的 include_router 是惰性 _IncludedRouter：真实路由在
original_router.routes 里（installer 在 include 前已就地替换，故即为
有效表）。本脚本展开全部 _IncludedRouter + 顶层 APIRoute，只保留
endpoint 模块在 backend.emby_server.* 的路由，并按 router 对象
identity 标注归属（emby_router / search_router / preflight_router /
other）。

用法：python /tmp/introspect_routes.py em|ea > out.json
"""
import json
import sys


def router_names():
    from backend.emby_server.api import emby_router
    from backend.emby_server.play_preflight_api import preflight_router
    from backend.emby_server.search_api import search_router

    return {
        id(emby_router): "emby_router",
        id(search_router): "search_router",
        id(preflight_router): "preflight_router",
    }


def collect(app, names):
    from fastapi.routing import APIRoute

    out = []

    def add(route, router_name):
        ep = route.endpoint
        mod = getattr(ep, "__module__", "") or ""
        if not mod.startswith("backend.emby_server"):
            return
        out.append(
            {
                "methods": sorted(
                    m for m in (route.methods or []) if m not in ("HEAD", "OPTIONS")
                ),
                "path": route.path,
                "name": route.name,
                "endpoint": f"{mod}.{getattr(ep, '__qualname__', '?')}",
                "router": router_name,
            }
        )

    for r in app.routes:
        if isinstance(r, APIRoute):
            add(r, "app")
        elif type(r).__name__ == "_IncludedRouter":
            rn = names.get(id(r.original_router), "other")
            for sub in r.original_router.routes:
                if isinstance(sub, APIRoute):
                    add(sub, rn)
    out.sort(key=lambda x: (x["path"], x["methods"], x["endpoint"]))
    return out


which = sys.argv[1] if len(sys.argv) > 1 else "em"
if which == "ea":
    import emby_api.main as m
else:
    import backend.main as m

routes = collect(m.app, router_names())
print(json.dumps({"app": which, "count": len(routes), "routes": routes}, ensure_ascii=False, indent=1))
