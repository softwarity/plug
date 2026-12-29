import { Component, CUSTOM_ELEMENTS_SCHEMA, DOCUMENT, ElementRef, inject, PLATFORM_ID, signal, viewChild } from '@angular/core';
import { isPlatformBrowser } from '@angular/common';
import { NavigationEnd, Router, RouterOutlet, RouterLink, RouterLinkActive, Scroll } from '@angular/router';
import { filter } from 'rxjs/operators';
import { MatIconModule, MatIconRegistry } from '@angular/material/icon';
import { PageMeta } from './page-meta';

interface DocLink {
  path: string;
  label: string;
  icon: string;
  // A product logo instead of a Material glyph. Meerkat has one, and a real mark
  // says what `shield_person` could only gesture at. The mark is INLINE in the
  // template rather than an <img>: it is drawn in currentColor, and a SVG loaded
  // through <img> is isolated from this page's colours, so it would have come out
  // black instead of taking the same accent as the glyphs beside it.
  logo?: string;
}

@Component({
  selector: 'app-root',
  imports: [RouterOutlet, RouterLink, RouterLinkActive, MatIconModule],
  schemas: [CUSTOM_ELEMENTS_SCHEMA],
  templateUrl: './app.component.html',
  styleUrl: './app.component.scss',
})
export class AppComponent {
  private readonly content = viewChild<ElementRef<HTMLElement>>('content');

  // The page being read, without its query or its anchor: '/', '/install'.
  // The header is lighter on a phone away from the home page, and the skip
  // link names the page it stays on.
  protected readonly path = signal('/');
  // The documentation menu of a narrow screen, folded until it is asked for.
  // Beside the content, on a wide screen, the menu is always there and this
  // is not read.
  protected readonly navOpen = signal(false);

  constructor() {
    const iconRegistry = inject(MatIconRegistry);
    const router = inject(Router);
    const doc = inject(DOCUMENT);
    // Use Material Symbols (loaded in index.html) as the default glyph set for every <mat-icon>.
    iconRegistry.setDefaultFontSetClass('material-symbols-outlined');
    inject(PageMeta).start();
    // At build time too: the header and the skip link are rendered for the
    // page they are on. A page that was asked for folds the menu it was
    // picked from.
    router.events.pipe(filter((e): e is NavigationEnd => e instanceof NavigationEnd)).subscribe((e) => {
      this.path.set(e.urlAfterRedirects.split(/[?#]/)[0]);
      this.navOpen.set(false);
    });
    // Focus belongs to a reader's browser, not to the build that renders the
    // pages ahead of time.
    if (!isPlatformBrowser(inject(PLATFORM_ID))) return;

    // Move focus to where the reader has just been taken.
    //
    // A single-page router swaps the content and leaves focus exactly where it
    // was: on the link that was just followed. A keyboard user then tabs
    // through the entire menu again to reach the page they asked for, and a
    // screen reader says nothing about having arrived anywhere. The route titles
    // handle the announcement; this handles where you are.
    //
    // The router scrolls (app.config.ts) and says so with a Scroll event, which
    // is the moment to follow it: to the heading an anchor names, so that the
    // next Tab starts from the section and not from the top of the page, and
    // otherwise to the content when the page changed. A heading takes focus
    // from here only, never from Tab, hence the tabindex of -1. Focus never
    // scrolls by itself: where the page stands is the router's decision, the
    // position restored by the Back button included.
    let shown: string | undefined;
    router.events.pipe(filter((e): e is Scroll => e instanceof Scroll)).subscribe((e) => {
      const page = this.path();
      const heading = !e.position && e.anchor ? doc.getElementById(e.anchor) : null;
      const target = heading ?? (page !== shown ? this.content()?.nativeElement : null);
      shown = page;
      if (!target) return;
      if (!target.hasAttribute('tabindex')) target.setAttribute('tabindex', '-1');
      target.focus({ preventScroll: true });
    });
  }

  // The skip link is a real link to the content of this page, which is what a
  // browser without scripts follows. With them, the address keeps no anchor.
  protected skipToContent(e: Event): void {
    e.preventDefault();
    this.content()?.nativeElement.focus();
  }

  protected readonly links: DocLink[] = [
    { path: '/', label: 'About', icon: 'sync_alt' },
    { path: '/comparison', label: 'Compared to others', icon: 'compare_arrows' },
    { path: '/getting-started', label: 'Getting started', icon: 'rocket_launch' },
    { path: '/install', label: 'Install', icon: 'download' },
    { path: '/use-cases', label: 'Use cases', icon: 'lightbulb' },
    { path: '/cli', label: 'CLI reference', icon: 'terminal' },
    { path: '/build-tools', label: 'From your build tool', icon: 'integration_instructions' },
    { path: '/how-it-works', label: 'How it works', icon: 'account_tree' },
    { path: '/under-the-hood', label: 'Under the hood', icon: 'build' },
    { path: '/profiles', label: 'Profiles & versions', icon: 'settings' },
    { path: '/swarm', label: 'Docker, Compose & Swarm', icon: 'dns' },
    { path: '/kubernetes', label: 'Kubernetes & OpenShift', icon: 'hub' },
    { path: '/mcp', label: 'MCP for AI agents', icon: 'smart_toy' },
    { path: '/security', label: 'Security model', icon: 'shield' },
    { path: '/meerkat', label: 'Meerkat', icon: 'shield_person', logo: 'meerkat' },
    { path: '/integration', label: 'Integration', icon: 'extension' },
    { path: '/troubleshooting', label: 'Troubleshooting', icon: 'troubleshoot' },
    { path: '/continuous-deployment', label: 'CD & GitOps', icon: 'autorenew' },
    { path: '/coverage', label: 'Coverage matrix', icon: 'table_chart' },
    { path: '/roadmap', label: 'Roadmap', icon: 'map' },
  ];
}
