# Writes <page>.html.md next to every documentation page: its Markdown source after Liquid, for AI agents
# (https://agentdocsspec.com). Liquid is rendered a second time here because Jekyll has no hook
# between Liquid and Markdown conversion.
Jekyll::Hooks.register :pages, :pre_render do |page, payload|
  next unless page.ext == ".md" && page.html? && page.data["sitemap_include"]

  site = page.site
  registers = { :site => site, :page => payload["page"], :markdown_twin => true }
  # `markdown_twin` lets includes render a Markdown form instead of HTML widgets.
  context = Liquid::Context.new([{ "markdown_twin" => true }, payload], {}, registers, true)
  body = Liquid::Template.parse(page.content).render!(context)
  # SSI is not processed for Markdown responses, such a twin would be empty.
  next if body.include?("<!--#include")

  index = "#{site.config["url"]}#{site.config["canonical_url_prefix"]}/llms.txt"
  page.data["markdown_twin"] = "# #{page.data["title"]}\n\n> For AI agents: the documentation index is at #{index}\n\n#{body}"
end

Jekyll::Hooks.register :pages, :post_write do |page|
  twin = page.data["markdown_twin"]
  File.write("#{page.destination(page.site.dest)}.md", twin) if twin
end
