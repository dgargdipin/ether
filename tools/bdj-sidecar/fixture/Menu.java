// SPDX-License-Identifier: CC0-1.0
import java.awt.Color;
import java.awt.Component;
import java.awt.Font;
import java.awt.Graphics;
import java.awt.event.KeyAdapter;
import java.awt.event.KeyEvent;
import java.awt.event.MouseAdapter;
import java.awt.event.MouseEvent;
import java.io.IOException;
import java.net.InetSocketAddress;
import java.net.Socket;
import javax.tv.xlet.Xlet;
import javax.tv.xlet.XletContext;
import org.bluray.ui.event.HRcEvent;
import org.dvb.event.EventManager;
import org.dvb.event.UserEvent;
import org.dvb.event.UserEventListener;
import org.dvb.event.UserEventRepository;
import org.havi.ui.HScene;
import org.havi.ui.HTextButton;
import org.havi.ui.HSceneFactory;
import org.havi.ui.event.HMouseCapabilities;

public class Menu implements Xlet, UserEventListener {
    private HScene scene;
    private Card card;
    private volatile Color color = Color.BLUE;
    private volatile String caption = "Ether BD-J fixture";

    public void initXlet(XletContext context) {
        scene = HSceneFactory.getInstance().getDefaultHScene();
        card = new Card();
        card.setBounds(0, 0, 1920, 1080);
        scene.add(card);
        // With direct pointer support the hit target is an offset child
        // distinct from the component that owns keyboard focus.
        boolean directPointer = HMouseCapabilities.getInputDeviceSupported();
        Component target = card;
        if (directPointer) {
            target = new Component() {};
            target.setBounds(30, 30, 40, 40);
            scene.add(target, 0);
        }
        target.addMouseListener(new MouseAdapter() {
            public void mousePressed(MouseEvent event) {
                int want = directPointer ? 20 : 50;
                if (event.getX() == want && event.getY() == want) {
                    event.consume();
                    color = Color.RED;
                    caption = "Pointer received";
                    card.repaint();
                }
            }
        });
        HTextButton focusTarget = new HTextButton() {
            public void paint(Graphics g) {}
        };
        focusTarget.setBounds(100, 30, 160, 40);
        focusTarget.addKeyListener(new KeyAdapter() {
            public void keyPressed(KeyEvent event) {
                if (event.getKeyCode() == KeyEvent.VK_ENTER) {
                    color = Color.YELLOW;
                    caption = "Focus target activated";
                    card.repaint();
                }
            }
        });
        scene.add(focusTarget, 0);
        UserEventRepository keys = new UserEventRepository("Fixture");
        keys.addAllArrowKeys();
        keys.addKey(HRcEvent.VK_POPUP_MENU);
        EventManager.getInstance().addUserEventListener(this, keys);
    }

    public void startXlet() {
        try (Socket socket = new Socket()) {
            socket.connect(new InetSocketAddress("127.0.0.1", 9), 100);
            color = Color.MAGENTA;
        } catch (SecurityException expected) {
            // The Xlet policy denies connecting even to loopback.
        } catch (IOException e) {
            color = Color.MAGENTA; // The Java policy should deny before socket IO.
        }
        scene.setVisible(true);
        card.requestFocus();
        card.repaint();
    }

    public void userEventReceived(UserEvent event) {
        if (event.getCode() == HRcEvent.VK_POPUP_MENU) {
            color = Color.ORANGE;
            caption = "Popup key received";
        } else {
            color = Color.GREEN;
            caption = "Key received";
        }
        card.repaint();
    }

    public void pauseXlet() { scene.setVisible(false); }

    public void destroyXlet(boolean unconditional) {
        EventManager.getInstance().removeUserEventListener(this);
        HSceneFactory.getInstance().dispose(scene);
    }

    private class Card extends Component {
        public void paint(Graphics g) {
            // Optional disc artwork can be absent when a menu is painted.
            g.drawImage(null, 0, 0, 32, 32, 0, 0, 32, 32, this);
            g.setColor(color);
            g.fillRect(0, 0, 512, 160);
            g.setColor(Color.WHITE);
            g.setFont(new Font("Dialog", Font.BOLD, 36));
            g.drawString(caption, 22, 80);
        }
    }
}
