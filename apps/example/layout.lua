local M = {}

function M.page(title, body)
    return html.page {
        title = title .. " - Hoosier",
        head = { html.link { rel = "stylesheet", href = "/static/style.css" } },
        html.main(body),
    }
end

return M
