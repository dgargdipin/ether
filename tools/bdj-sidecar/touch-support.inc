// SPDX-License-Identifier: LGPL-2.1-or-later
// Inserted inside java.awt.BDJHelper by prepare.py.
    public interface TouchReporter {
        void report(int strategy, int[] bounds);
    }

    private static final int SNAPSHOT = 0, POINTER = 1, FOCUS_COMPONENT = 2, UNSUPPORTED = 3;
    private static final int[] NO_TARGETS = new int[0];
    private static final java.util.concurrent.atomic.AtomicBoolean touchSnapshotPending =
            new java.util.concurrent.atomic.AtomicBoolean();
    private static final java.util.concurrent.atomic.AtomicBoolean touchTreeDumped =
            new java.util.concurrent.atomic.AtomicBoolean();

    public static boolean postTouch(final int point, final TouchReporter reporter) {
        final Component focus = globalFocus();
        final EventQueue queue = focus == null ? null : BDToolkit.getEventQueue(focus);
        if (queue == null) {
            reporter.report(point == -1 ? SNAPSHOT : UNSUPPORTED, NO_TARGETS);
            return true;
        }
        if (point == -1 && !touchSnapshotPending.compareAndSet(false, true)) return true;
        queue.postEvent(new InvocationEvent(Toolkit.getDefaultToolkit(), new Runnable() {
            public void run() {
                try {
                    Component owner = globalFocus();
                    if (owner == null || BDToolkit.getEventQueue(owner) != queue) {
                        reporter.report(point == -1 ? SNAPSHOT : UNSUPPORTED, NO_TARGETS);
                        return;
                    }
                    Component root = rootOf(owner);
                    if (point == -1) {
                        reporter.report(SNAPSHOT, touchBounds(root));
                    } else {
                        if (touchTreeDumped.compareAndSet(false, true)) dumpTouchTree(owner);
                        dispatchTouch(queue, root, point >>> 16, point & 0xffff, reporter);
                    }
                } finally {
                    if (point == -1) touchSnapshotPending.set(false);
                }
            }
        }));
        return true;
    }

    private static Component globalFocus() {
        return KeyboardFocusManager.getCurrentKeyboardFocusManager().getGlobalFocusOwner();
    }

    private static Component rootOf(Component component) {
        while (component.getParent() != null) component = component.getParent();
        return component;
    }

    private static Component hit(Component root, int x, int y) {
        return root instanceof Container ? ((Container) root).findComponentAt(x, y) : null;
    }

    private static boolean actionable(Component component) {
        return component.isShowing() && component.isEnabled() && component.isFocusable()
                && (component instanceof org.havi.ui.HActionable
                || (component instanceof org.havi.ui.HNavigable && component.getKeyListeners().length != 0));
    }

    private static Component actionAt(Component root, int x, int y) {
        for (Component c = hit(root, x, y); c != null && c != root; c = c.getParent()) {
            if (actionable(c)) return c;
        }
        return null;
    }

    private static boolean mouseListener(Component target, int id) {
        if (id == MouseEvent.MOUSE_MOVED) {
            return target.getMouseMotionListeners().length != 0
                    || (target.eventMask & AWTEvent.MOUSE_MOTION_EVENT_MASK) != 0;
        }
        return target.getMouseListeners().length != 0
                || (target.eventMask & AWTEvent.MOUSE_EVENT_MASK) != 0;
    }

    private static MouseEvent dispatchMouse(Component root, int x, int y, int id,
            int button, int modifiers, long when) {
        for (Component c = hit(root, x, y); c != null && c != root; c = c.getParent()) {
            if (!mouseListener(c, id)) continue;
            int localX = x, localY = y;
            for (Component p = c; p != root; p = p.getParent()) {
                localX -= p.getX();
                localY -= p.getY();
            }
            MouseEvent event = new MouseEvent(c, id, when, modifiers, localX, localY,
                    id == MouseEvent.MOUSE_CLICKED ? 1 : 0, false, button);
            c.dispatchEvent(event);
            return event;
        }
        return null;
    }

    private static void dispatchTouch(final EventQueue queue, final Component root,
            final int x, final int y, final TouchReporter reporter) {
        final Component target = actionAt(root, x, y);
        long when = System.currentTimeMillis();
        dispatchMouse(root, x, y, MouseEvent.MOUSE_MOVED, MouseEvent.NOBUTTON, 0, when);
        MouseEvent pressed = dispatchMouse(root, x, y, MouseEvent.MOUSE_PRESSED,
                MouseEvent.BUTTON1, MouseEvent.BUTTON1_MASK, when);
        MouseEvent released = dispatchMouse(root, x, y, MouseEvent.MOUSE_RELEASED,
                MouseEvent.BUTTON1, MouseEvent.BUTTON1_MASK, when);
        MouseEvent clicked = dispatchMouse(root, x, y, MouseEvent.MOUSE_CLICKED,
                MouseEvent.BUTTON1, 0, when);
        if ((pressed != null && pressed.isConsumed()) || (released != null && released.isConsumed())
                || (clicked != null && clicked.isConsumed())) {
            reporter.report(POINTER, touchBounds(root));
            return;
        }
        // AWT listeners can activate without consuming. Never send a second
        // activation through ENTER after delivering mouse button events.
        if (pressed != null || released != null || clicked != null
                || target == null || actionAt(root, x, y) != target) {
            reporter.report(UNSUPPORTED, touchBounds(root));
            return;
        }
        target.requestFocus();
        queue.postEvent(new InvocationEvent(Toolkit.getDefaultToolkit(), new Runnable() {
            public void run() {
                KeyboardFocusManager keyboard = KeyboardFocusManager.getCurrentKeyboardFocusManager();
                if (keyboard.getGlobalFocusOwner() != target || actionAt(root, x, y) != target) {
                    reporter.report(UNSUPPORTED, touchBounds(root));
                    return;
                }
                // Pin the key to the verified owner. A queued global key could be
                // retargeted if the authored page changes before dispatch.
                long when = System.currentTimeMillis();
                keyboard.redispatchEvent(target, new KeyEvent(target, KeyEvent.KEY_PRESSED,
                        when, 0, KeyEvent.VK_ENTER, KeyEvent.CHAR_UNDEFINED));
                keyboard.redispatchEvent(target, new KeyEvent(target, KeyEvent.KEY_TYPED,
                        when, 0, KeyEvent.VK_UNDEFINED, '\n'));
                keyboard.redispatchEvent(target, new KeyEvent(target, KeyEvent.KEY_RELEASED,
                        when, 0, KeyEvent.VK_ENTER, KeyEvent.CHAR_UNDEFINED));
                reporter.report(FOCUS_COMPONENT, touchBounds(root));
            }
        }));
    }

    private static int[] touchBounds(Component root) {
        int[] bounds = new int[64];
        int length = appendTouchBounds(root, new Rectangle(0, 0, Math.min(root.getWidth(), 1920), Math.min(root.getHeight(), 1080)),
                0, 0, 0, bounds, 0, new int[] {128});
        int[] result = new int[length];
        System.arraycopy(bounds, 0, result, 0, length);
        return result;
    }

    private static int appendTouchBounds(Component c, Rectangle clip, int x, int y, int depth,
            int[] bounds, int length, int[] budget) {
        if (depth > 12 || budget[0]-- <= 0 || length == bounds.length || !c.isShowing()) return length;
        if (depth != 0) {
            x += c.getX();
            y += c.getY();
        }
        clip = clip.intersection(new Rectangle(x, y, c.getWidth(), c.getHeight()));
        if (clip.isEmpty()) return length;
        if (actionable(c) && actionAt(rootOf(c), clip.x + clip.width / 2, clip.y + clip.height / 2) == c) {
            bounds[length++] = clip.x;
            bounds[length++] = clip.y;
            bounds[length++] = clip.width;
            bounds[length++] = clip.height;
        }
        if (c instanceof Container) {
            Container parent = (Container)c;
            for (int i = 0; i < parent.getComponentCount() && budget[0] > 0 && length < bounds.length; i++) {
                length = appendTouchBounds(parent.getComponent(i), clip, x, y, depth + 1,
                        bounds, length, budget);
            }
        }
        return length;
    }
